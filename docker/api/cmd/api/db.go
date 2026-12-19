package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Cómo llega `api` a PostgreSQL. Las variables de siempre (`DB_HOST`,
// `DB_NAME`, `POSTGRES_USER`, `PGPASSWORD`) y, detrás, las de libpq (`PGHOST`,
// `PGDATABASE`, `PGUSER`), que son las que pone el Job de la migración.
var (
	dbHost   = env("db", "DB_HOST", "PGHOST")
	dbPuerto = env("5432", "DB_PORT", "PGPORT")
	dbNombre = env("tienda", "DB_NAME", "PGDATABASE")
	dbUser   = env("tienda", "POSTGRES_USER", "DB_USER", "PGUSER")
	dbPass   = env("", "PGPASSWORD", "DB_PASSWORD")
)

// dsn es la cadena de conexión, con cada valor entre comillas: una contraseña
// con espacios o con comillas no rompe nada.
func dsn() string {
	cita := func(s string) string {
		return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
	}
	return fmt.Sprintf("host=%s port=%s dbname=%s user=%s password=%s connect_timeout=3",
		cita(dbHost), cita(dbPuerto), cita(dbNombre), cita(dbUser), cita(dbPass))
}

// conectar abre una conexión suelta, para lo que no va por el pool: la
// migración y el arranque.
func conectar(ctx context.Context) (*pgx.Conn, error) {
	return pgx.Connect(ctx, dsn())
}

var pool *pgxpool.Pool

// abrirPool crea el pool sin esperar a la base: si no contesta, lo sigue
// intentando por detrás y `/readyz` dice que no mientras tanto. Una conexión
// que lleva un segundo parada se prueba antes de prestarla, así que una `db`
// que se cae se nota en la siguiente petición y no en la décima. Las
// conexiones que ya están abiertas sobreviven a un cambio de contraseña:
// PostgreSQL solo la comprueba al conectar.
func abrirPool() error {
	cfg, err := pgxpool.ParseConfig(dsn())
	if err != nil {
		return err
	}
	cfg.MinConns = 1
	cfg.MaxConns = int32(entero("DB_POOL_MAX", 5))
	pool, err = pgxpool.NewWithConfig(context.Background(), cfg)
	return err
}

// prepararDB crea la tabla y siembra datos. Idempotente: se puede llamar mil
// veces.
//
// Es lo que hacía siempre al arrancar, y se queda: sin Job de migración (el
// libro de Kubernetes no lo tiene) `api` sigue teniendo su catálogo. La
// migración 0001 hace lo mismo con IF NOT EXISTS, así que da igual quién
// llegue primero.
func prepararDB() error {
	ctx, cancelar := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelar()
	cn, err := conectar(ctx)
	if err != nil {
		return err
	}
	defer cn.Close(context.Background())
	if _, err := cn.Exec(ctx, `CREATE TABLE IF NOT EXISTS productos (
		id SERIAL PRIMARY KEY,
		nombre TEXT NOT NULL,
		precio NUMERIC(8,2) NOT NULL)`); err != nil {
		return err
	}
	var n int
	if err := cn.QueryRow(ctx, "SELECT COUNT(*) FROM productos").Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		_, err = cn.Exec(ctx, `INSERT INTO productos (nombre, precio) VALUES
			('Camiseta', 19.90), ('Zapatillas', 64.50), ('Gorra', 12.00), ('Sudadera', 39.95)`)
	}
	return err
}

type producto struct {
	ID     int64   `json:"id"`
	Nombre string  `json:"nombre"`
	Precio float64 `json:"precio"`
}

// Lo que espera una petición a que el pool le preste una conexión.
const esperaPool = 3 * time.Second

func leerProductos(ctx context.Context) ([]producto, error) {
	ctx, cancelar := context.WithTimeout(ctx, esperaPool)
	defer cancelar()
	filas, _ := pool.Query(ctx, "SELECT id, nombre, precio FROM productos ORDER BY id")
	lista, err := pgx.CollectRows(filas, func(f pgx.CollectableRow) (producto, error) {
		var p producto
		return p, f.Scan(&p.ID, &p.Nombre, &p.Precio)
	})
	if err != nil {
		return nil, err
	}
	logf("debug", "productos: %d filas desde db", len(lista))
	return lista, nil
}

// dbViva es la readinessProbe: ¿el pool puede prestar una conexión que responde?
func dbViva(ctx context.Context) bool {
	// Por debajo del segundo que espera la probe por defecto: con la base
	// caída, mejor un 503 a tiempo que un timeout.
	ctx, cancelar := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancelar()
	if _, err := pool.Exec(ctx, "SELECT 1"); err != nil {
		logf("debug", "db no responde: %v", err)
		return false
	}
	return true
}

type cliente struct {
	ID       int64  `json:"id"`
	Email    string `json:"email"`
	CreadoEn string `json:"creado_en"`
}

// La fecha como la escribe ISO 8601, en UTC y con microsegundos.
func fecha(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000-07:00")
}

func buscarClientes(ctx context.Context, email string) ([]cliente, error) {
	ctx, cancelar := context.WithTimeout(ctx, esperaPool)
	defer cancelar()
	consulta := "SELECT id, email, creado_en FROM clientes WHERE email = $1 ORDER BY id"
	if esquema >= 7 {
		consulta = "SELECT id, email, creado_en FROM clientes WHERE email_norm = lower(btrim($1)) ORDER BY id"
	}
	filas, _ := pool.Query(ctx, consulta, email)
	lista, err := pgx.CollectRows(filas, func(f pgx.CollectableRow) (cliente, error) {
		var c cliente
		var t time.Time
		err := f.Scan(&c.ID, &c.Email, &t)
		c.CreadoEn = fecha(t)
		return c, err
	})
	if lista == nil {
		lista = []cliente{}
	}
	return lista, err
}

func crearCliente(ctx context.Context, email string) (cliente, error) {
	ctx, cancelar := context.WithTimeout(ctx, esperaPool)
	defer cancelar()
	consulta := "INSERT INTO clientes (email) VALUES ($1) RETURNING id, creado_en"
	if esquema >= 7 {
		// Expand: escribe en las dos columnas, para que una 2.1.0 que siga
		// viva (el canary) encuentre `email` al día.
		consulta = "INSERT INTO clientes (email, email_norm) VALUES ($1, lower(btrim($1))) RETURNING id, creado_en"
	}
	c := cliente{Email: email}
	var t time.Time
	err := pool.QueryRow(ctx, consulta, email).Scan(&c.ID, &t)
	c.CreadoEn = fecha(t)
	return c, err
}
