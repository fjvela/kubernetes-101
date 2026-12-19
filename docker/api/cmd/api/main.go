// api — el backend de la tienda del libro «Kubernetes 101».
//
// Habla con `db` (PostgreSQL) y con `cache` (Redis). Expone lo justo para que
// las probes, el HPA y las NetworkPolicy del libro tengan algo real que medir.
//
// Rutas:
//
//	GET  /healthz        vivo (no comprueba dependencias)  -> livenessProbe
//	GET  /readyz         listo (sí las comprueba)          -> readinessProbe
//	GET  /metrics        métricas en formato Prometheus
//	GET  /api/productos  lee de la base de datos, cachea en Redis
//	GET  /api/visitas    incrementa un contador en Redis
//	GET  /api/quemar     consume CPU a propósito, para ver escalar al HPA
//	GET  /api/clientes   busca un cliente por correo (?email=)
//	POST /api/clientes   da de alta un cliente ({"email": "..."})
//
// Y una orden aparte, la herramienta de migraciones (ver migrate.go):
//
//	/api migrate up
//
// Lo que cambia de una versión a otra no está en el código, está en la
// construcción: la versión y la tasa de errores van en el binario (-ldflags) y
// las migraciones que trae, de las que sale el esquema, las elige el
// Dockerfile.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Los fija la construcción: -ldflags "-X main.version=2.2.0 -X main.tasaErrores=0.10".
// Las variables de entorno APP_VERSION y TASA_ERRORES mandan sobre ellos.
var (
	version     = "2.1.0"
	tasaErrores = "0"
)

var (
	puerto        = entero("APP_PORT", 8080)
	cacheHost     = env("cache", "CACHE_HOST")
	cachePuerto   = entero("CACHE_PORT", 6379)
	arranqueLento = entero("ARRANQUE_LENTO_SEGUNDOS", 5)

	inicio = time.Now()
	listo  atomic.Bool

	// La última migración que trae la imagen. Desde la 7, `email_norm` existe
	// y `api` la escribe y busca por ella; antes, solo conoce `email`.
	esquema int
	tasa    float64
	cache   *Cache
)

// Las rutas que se cuentan con su nombre en http_requests_total. Cualquier
// otra cuenta como "otra": una etiqueta por cada URL inventada que llegue
// haría crecer las series sin límite.
var rutas = []string{"/healthz", "/readyz", "/metrics", "/api/productos", "/api/visitas",
	"/api/quemar", "/api/clientes"}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		os.Exit(migrar(os.Args[2:]))
	}

	if v := os.Getenv("APP_VERSION"); v != "" {
		version = v
	}
	if v := os.Getenv("TASA_ERRORES"); v != "" {
		tasaErrores = v
	}
	tasa, _ = strconv.ParseFloat(tasaErrores, 64)

	var err error
	if esquema, err = ultimaConocida(); err != nil {
		fmt.Fprintln(os.Stderr, "api:", err)
		os.Exit(1)
	}
	cache = &Cache{Direccion: net.JoinHostPort(cacheHost, strconv.Itoa(cachePuerto)), Espera: 2 * time.Second}
	if err := abrirPool(); err != nil {
		fmt.Fprintln(os.Stderr, "api:", err)
		os.Exit(1)
	}

	go arrancar()
	logf("info", "api %s (esquema %d) escuchando en :%d", version, esquema, puerto)
	servidor := &http.Server{
		Addr:              fmt.Sprintf(":%d", puerto),
		Handler:           http.HandlerFunc(atender),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := servidor.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "api:", err)
		os.Exit(1)
	}
}

// arrancar simula una aplicación que tarda en estar lista: eso justifica la
// startupProbe.
func arrancar() {
	time.Sleep(time.Duration(arranqueLento) * time.Second)
	for intento := 1; intento <= 30; intento++ {
		err := prepararDB()
		if err == nil {
			break
		}
		logf("warn", "esperando a la base de datos (%d/30): %v", intento, err)
		time.Sleep(2 * time.Second)
	}
	listo.Store(true)
	logf("info", "api lista")
}

// ──────────────────────────────────────────────────────────────────────── logs
// LOG_LEVEL=info (el valor por defecto) escribe lo de siempre: el arranque y
// una línea por petición. debug añade lo que pasa por dentro (cache, SQL);
// warn y error se quedan solo con los problemas.
var niveles = map[string]int{"debug": 10, "info": 20, "warn": 30, "warning": 30, "error": 40}

var nivel = func() int {
	if n, ok := niveles[strings.ToLower(strings.TrimSpace(os.Getenv("LOG_LEVEL")))]; ok {
		return n
	}
	return 20
}()

func logf(n, formato string, args ...any) {
	if niveles[n] >= nivel {
		fmt.Printf(formato+"\n", args...)
	}
}

// ─────────────────────────────────────────────────────────────────── métricas
var metricas struct {
	sync.Mutex
	peticiones, errores, hits, misses int64
	// http_requests_total, por (método, ruta, código). Las rutas de las
	// probes y de /metrics no cuentan: son del kubelet y de Prometheus, no
	// tráfico.
	porRuta map[[3]string]int64
}

func sumar(c *int64) {
	metricas.Lock()
	*c++
	metricas.Unlock()
}

func contar(metodo, ruta string, codigo int) {
	if ruta == "/healthz" || ruta == "/readyz" || ruta == "/metrics" {
		return
	}
	etiqueta := "otra"
	if ruta == "/" || ruta == "/api" || ruta == "/api/" || slices.Contains(rutas, ruta) {
		etiqueta = ruta
	}
	metricas.Lock()
	if metricas.porRuta == nil {
		metricas.porRuta = map[[3]string]int64{}
	}
	metricas.porRuta[[3]string{metodo, etiqueta, strconv.Itoa(codigo)}]++
	metricas.Unlock()
}

// ────────────────────────────────────────────────────────────────── servidor

// respuesta guarda el código que se devolvió, para el log y para la métrica.
type respuesta struct {
	http.ResponseWriter
	codigo int
}

func (r *respuesta) WriteHeader(codigo int) {
	r.codigo = codigo
	r.ResponseWriter.WriteHeader(codigo)
}

func atender(w http.ResponseWriter, r *http.Request) {
	resp := &respuesta{ResponseWriter: w, codigo: http.StatusOK}
	ruta := r.URL.Path
	sumar(&metricas.peticiones)

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		get(resp, r, ruta)
		contar(http.MethodGet, ruta, resp.codigo)
	case http.MethodPost:
		post(resp, r, ruta)
		contar(http.MethodPost, ruta, resp.codigo)
	default:
		responderJSON(resp, http.StatusMethodNotAllowed, map[string]string{"error": "método no admitido"})
	}

	cliente, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		cliente = r.RemoteAddr
	}
	logf("info", "%s \"%s %s %s\" %d -", cliente, r.Method, r.URL.RequestURI(), r.Proto, resp.codigo)
}

// falloInyectado es la 2.2.0-malo: una parte de las peticiones de /api acaba en 500.
func falloInyectado(w http.ResponseWriter, ruta string) bool {
	if tasa > 0 && strings.HasPrefix(ruta, "/api/") && rand.Float64() < tasa {
		sumar(&metricas.errores)
		responderJSON(w, http.StatusInternalServerError, struct {
			Error   string `json:"error"`
			Version string `json:"version"`
		}{"fallo interno", version})
		return true
	}
	return false
}

func get(w http.ResponseWriter, r *http.Request, ruta string) {
	if falloInyectado(w, ruta) {
		return
	}
	var err error
	switch ruta {
	case "/healthz":
		responderJSON(w, http.StatusOK, struct {
			Estado string  `json:"estado"`
			Uptime float64 `json:"uptime"`
		}{"vivo", uptime()})
	case "/readyz":
		readyz(w, r)
	case "/metrics":
		exponerMetricas(w)
	// Con y sin barra final: `location /api/` de nginx solo captura la ruta
	// con barra, así que desde `web` esta es la única forma de llegar aquí.
	// Sin `/api/` en la lista, el botón «Quién responde» de la página
	// contesta 404.
	case "/", "/api", "/api/":
		pod := os.Getenv("POD_NAME")
		if pod == "" {
			pod, _ = os.Hostname()
		}
		responderJSON(w, http.StatusOK, struct {
			Servicio string   `json:"servicio"`
			Version  string   `json:"version"`
			Esquema  int      `json:"esquema"`
			Pod      string   `json:"pod"`
			Nodo     string   `json:"nodo"`
			Rutas    []string `json:"rutas"`
		}{"api", version, esquema, pod, env("desconocido", "NODE_NAME"), rutas})
	case "/api/productos":
		err = productos(w, r)
	case "/api/visitas":
		var n int64
		if n, err = cache.Incr("tienda:visitas"); err == nil {
			responderJSON(w, http.StatusOK, map[string]int64{"visitas": n})
		}
	case "/api/quemar":
		// Un solo hilo dando vueltas: un núcleo entero durante 5 segundos.
		fin := time.Now().Add(5 * time.Second)
		for time.Now().Before(fin) {
		}
		responderJSON(w, http.StatusOK, map[string]string{"quemado": "5s de CPU"})
	case "/api/clientes":
		email := r.URL.Query().Get("email")
		if email == "" {
			responderJSON(w, http.StatusBadRequest, map[string]string{"error": "falta ?email="})
			return
		}
		var encontrados []cliente
		if encontrados, err = buscarClientes(r.Context(), email); err == nil {
			responderJSON(w, http.StatusOK, map[string][]cliente{"clientes": encontrados})
		}
	default:
		noEncontrado(w, ruta)
	}
	if err != nil {
		errorInterno(w, r, err)
	}
}

func post(w http.ResponseWriter, r *http.Request, ruta string) {
	if falloInyectado(w, ruta) {
		return
	}
	if ruta != "/api/clientes" {
		noEncontrado(w, ruta)
		return
	}
	// El correo se guarda tal cual llega, con sus mayúsculas y sus espacios:
	// es lo que `email_norm` viene a arreglar.
	var cuerpo struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&cuerpo); err != nil ||
		strings.TrimSpace(cuerpo.Email) == "" {
		responderJSON(w, http.StatusBadRequest, map[string]string{"error": `el cuerpo tiene que ser {"email": "..."}`})
		return
	}
	nuevo, err := crearCliente(r.Context(), cuerpo.Email)
	if err != nil {
		errorInterno(w, r, err)
		return
	}
	responderJSON(w, http.StatusCreated, nuevo)
}

func noEncontrado(w http.ResponseWriter, ruta string) {
	responderJSON(w, http.StatusNotFound, struct {
		Error string `json:"error"`
		Ruta  string `json:"ruta"`
	}{"no encontrado", ruta})
}

func errorInterno(w http.ResponseWriter, r *http.Request, err error) {
	sumar(&metricas.errores)
	// Sin migraciones (el libro de Kubernetes no las aplica) no hay tabla
	// `clientes`: se dice qué falta en vez de soltar el error de SQL.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703") {
		responderJSON(w, http.StatusServiceUnavailable, struct {
			Error   string `json:"error"`
			Detalle string `json:"detalle"`
			Arreglo string `json:"arreglo"`
		}{"el esquema de la base de datos no tiene lo que esta ruta necesita", pgErr.Message,
			"aplica las migraciones: migrate up"})
		return
	}
	logf("error", "error en %s %s: %v", r.Method, r.URL.RequestURI(), err)
	responderJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

func readyz(w http.ResponseWriter, r *http.Request) {
	if !listo.Load() {
		responderJSON(w, http.StatusServiceUnavailable, map[string]string{"estado": "arrancando"})
		return
	}
	estado := struct {
		Estado string `json:"estado"`
		DB     bool   `json:"db"`
		Cache  bool   `json:"cache"`
	}{DB: dbViva(r.Context())}
	estado.Cache = cache.Ping() == nil
	codigo := http.StatusOK
	estado.Estado = "listo"
	if !estado.DB || !estado.Cache {
		codigo, estado.Estado = http.StatusServiceUnavailable, "degradado"
	}
	responderJSON(w, codigo, estado)
}

func productos(w http.ResponseWriter, r *http.Request) error {
	const clave = "tienda:productos"
	if guardado, err := cache.Get(clave); err == nil && guardado != "" {
		sumar(&metricas.hits)
		logf("debug", "productos: desde la cache")
		responder(w, http.StatusOK, "application/json; charset=utf-8", []byte(guardado))
		return nil
	}
	sumar(&metricas.misses)
	lista, err := leerProductos(r.Context())
	if err != nil {
		return err
	}
	datos := aJSON(struct {
		Origen    string     `json:"origen"`
		Productos []producto `json:"productos"`
	}{"db", lista})
	_ = cache.Set(clave, string(datos), 30)
	responder(w, http.StatusOK, "application/json; charset=utf-8", datos)
	return nil
}

func exponerMetricas(w http.ResponseWriter) {
	metricas.Lock()
	m := struct{ peticiones, errores, hits, misses int64 }{
		metricas.peticiones, metricas.errores, metricas.hits, metricas.misses}
	claves := make([][3]string, 0, len(metricas.porRuta))
	porRuta := make(map[[3]string]int64, len(metricas.porRuta))
	for k, v := range metricas.porRuta {
		claves = append(claves, k)
		porRuta[k] = v
	}
	metricas.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "# HELP api_peticiones_total Peticiones HTTP atendidas.\n"+
		"# TYPE api_peticiones_total counter\napi_peticiones_total %d\n", m.peticiones)
	fmt.Fprintf(&b, "# HELP api_errores_total Peticiones que terminaron en error.\n"+
		"# TYPE api_errores_total counter\napi_errores_total %d\n", m.errores)
	fmt.Fprintf(&b, "# HELP api_cache_hits_total Respuestas servidas desde la cache.\n"+
		"# TYPE api_cache_hits_total counter\napi_cache_hits_total %d\n", m.hits)
	fmt.Fprintf(&b, "# HELP api_cache_misses_total Respuestas que tuvieron que ir a la base.\n"+
		"# TYPE api_cache_misses_total counter\napi_cache_misses_total %d\n", m.misses)
	fmt.Fprintf(&b, "# HELP api_uptime_segundos Segundos desde el arranque del proceso.\n"+
		"# TYPE api_uptime_segundos gauge\napi_uptime_segundos %g\n", uptime())
	// La métrica que lee el AnalysisTemplate del despliegue progresivo, con
	// el nombre y la etiqueta `code` de la convención de Prometheus.
	b.WriteString("# HELP http_requests_total Peticiones HTTP atendidas, sin las probes ni /metrics.\n" +
		"# TYPE http_requests_total counter\n")
	sort.Slice(claves, func(i, j int) bool {
		for n := range 3 {
			if claves[i][n] != claves[j][n] {
				return claves[i][n] < claves[j][n]
			}
		}
		return false
	})
	for _, k := range claves {
		fmt.Fprintf(&b, "http_requests_total{method=%q,path=%q,code=%q} %d\n", k[0], k[1], k[2], porRuta[k])
	}
	responder(w, http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", []byte(b.String()))
}

// ────────────────────────────────────────────────────────────────── utilidades

func responder(w http.ResponseWriter, codigo int, tipo string, datos []byte) {
	w.Header().Set("Content-Type", tipo)
	w.Header().Set("Content-Length", strconv.Itoa(len(datos)))
	w.WriteHeader(codigo)
	_, _ = w.Write(datos)
}

func responderJSON(w http.ResponseWriter, codigo int, v any) {
	responder(w, codigo, "application/json; charset=utf-8", aJSON(v))
}

// aJSON sangra con dos espacios y deja los acentos y los `<` tal cual.
func aJSON(v any) []byte {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return []byte(`{"error": "no se pudo serializar la respuesta"}`)
	}
	return []byte(strings.TrimSuffix(b.String(), "\n"))
}

func uptime() float64 {
	return math.Round(time.Since(inicio).Seconds()*10) / 10
}

func env(defecto string, nombres ...string) string {
	for _, n := range nombres {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return defecto
}

func entero(nombre string, defecto int) int {
	if n, err := strconv.Atoi(os.Getenv(nombre)); err == nil {
		return n
	}
	return defecto
}
