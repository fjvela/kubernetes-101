#!/usr/bin/env python3
"""
api — el backend de la tienda del libro «Kubernetes 101».

Habla con `db` (PostgreSQL) y con `cache` (Redis). Expone lo justo para que
las probes, el HPA y las NetworkPolicy del libro tengan algo real que medir.

Rutas:
  GET /healthz        vivo (no comprueba dependencias)  -> livenessProbe
  GET /readyz         listo (sí las comprueba)          -> readinessProbe
  GET /metrics        métricas en formato Prometheus
  GET /api/productos  lee de la base de datos, cachea en Redis
  GET /api/visitas    incrementa un contador en Redis
  GET /api/quemar     consume CPU a propósito, para ver escalar al HPA
  GET /api/clientes   busca un cliente por correo (?email=)
  POST /api/clientes  da de alta un cliente ({"email": "..."})

Y una orden aparte, la herramienta de migraciones (ver migrar.py):

  python main.py migrate up      (o `migrate up`, que es lo mismo)

Lo que cambia de una versión a otra no está en el código, está en la imagen:
`APP_VERSION`, los ficheros de migrations/ que trae (de ahí sale ESQUEMA) y
`TASA_ERRORES`, el porcentaje de 500 que devuelve a propósito la 2.2.0-malo.
"""
import json
import os
import random
import socket
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

import conexion
import migrar

PUERTO = int(os.environ.get("APP_PORT", "8080"))
CACHE_HOST = os.environ.get("CACHE_HOST", "cache")
CACHE_PORT = int(os.environ.get("CACHE_PORT", "6379"))
ARRANQUE_LENTO = int(os.environ.get("ARRANQUE_LENTO_SEGUNDOS", "5"))
VERSION = os.environ.get("APP_VERSION", "2.1.0")
TASA_ERRORES = float(os.environ.get("TASA_ERRORES", "0") or 0)

# La última migración que trae la imagen. Desde la 7, `email_norm` existe y
# `api` la escribe y busca por ella; antes, solo conoce `email`.
ESQUEMA = migrar.ultima_conocida()

INICIO = time.time()
LISTO = threading.Event()
METRICAS = {"peticiones": 0, "errores": 0, "cache_hits": 0, "cache_misses": 0}
# http_requests_total, por (método, ruta, código). Las rutas de las probes y
# de /metrics no cuentan: son del kubelet y de Prometheus, no tráfico.
PETICIONES = {}
RUTAS_SIN_CONTAR = {"/healthz", "/readyz", "/metrics"}
RUTAS = ["/healthz", "/readyz", "/metrics", "/api/productos", "/api/visitas",
         "/api/quemar", "/api/clientes"]
CANDADO = threading.Lock()


# ──────────────────────────────────────────────────────────────────────── logs
# LOG_LEVEL=info (el valor por defecto) escribe lo de siempre: el arranque y
# una línea por petición. debug añade lo que pasa por dentro (cache, SQL);
# warn y error se quedan solo con los problemas.
NIVELES = {"debug": 10, "info": 20, "warn": 30, "warning": 30, "error": 40}
NIVEL = NIVELES.get(os.environ.get("LOG_LEVEL", "info").strip().lower(), 20)


def log(nivel, mensaje):
    if NIVELES[nivel] >= NIVEL:
        print(mensaje, flush=True)


# ─────────────────────────────────────────────────────────── Redis (RESP mínimo)
class Cache:
    """Cliente Redis diminuto. Suficiente para GET, SET e INCR."""

    def __init__(self, host, port, timeout=2.0):
        self.host, self.port, self.timeout = host, port, timeout

    def _mandar(self, *partes):
        cmd = f"*{len(partes)}\r\n".encode()
        for p in partes:
            b = str(p).encode()
            cmd += b"$" + str(len(b)).encode() + b"\r\n" + b + b"\r\n"
        with socket.create_connection((self.host, self.port), self.timeout) as s:
            s.sendall(cmd)
            return self._leer(s.makefile("rb"))

    @staticmethod
    def _leer(f):
        linea = f.readline().strip()
        if not linea:
            raise ConnectionError("respuesta vacía de Redis")
        marca, resto = linea[:1], linea[1:]
        if marca in (b"+", b":"):
            return resto.decode()
        if marca == b"-":
            raise RuntimeError(resto.decode())
        if marca == b"$":
            n = int(resto)
            if n == -1:
                return None
            dato = f.read(n)
            f.read(2)
            return dato.decode()
        raise RuntimeError(f"respuesta inesperada: {linea!r}")

    def get(self, k):
        return self._mandar("GET", k)

    def set(self, k, v, ttl=30):
        return self._mandar("SET", k, v, "EX", ttl)

    def incr(self, k):
        return self._mandar("INCR", k)

    def ping(self):
        return self._mandar("PING") == "PONG"


cache = Cache(CACHE_HOST, CACHE_PORT)


# ──────────────────────────────────────────────────────────────────── PostgreSQL
def preparar_db():
    """Crea la tabla y siembra datos. Idempotente: se puede llamar mil veces.

    Es lo que hacía siempre al arrancar, y se queda: sin Job de migración (el
    libro de Kubernetes no lo tiene) `api` sigue teniendo su catálogo. La
    migración 0001 hace lo mismo con IF NOT EXISTS, así que da igual quién
    llegue primero.
    """
    with conexion.directa() as cn, cn.cursor() as cur:
        cur.execute(
            "CREATE TABLE IF NOT EXISTS productos ("
            "  id SERIAL PRIMARY KEY,"
            "  nombre TEXT NOT NULL,"
            "  precio NUMERIC(8,2) NOT NULL)"
        )
        cur.execute("SELECT COUNT(*) FROM productos")
        if cur.fetchone()[0] == 0:
            cur.executemany(
                "INSERT INTO productos (nombre, precio) VALUES (%s, %s)",
                [("Camiseta", 19.90), ("Zapatillas", 64.50),
                 ("Gorra", 12.00), ("Sudadera", 39.95)],
            )
        cn.commit()


def leer_productos():
    with conexion.pool().connection() as cn:
        filas = cn.execute("SELECT id, nombre, precio FROM productos ORDER BY id").fetchall()
    log("debug", f"productos: {len(filas)} filas desde db")
    return [{"id": i, "nombre": n, "precio": float(p)} for i, n, p in filas]


def db_viva():
    """La readinessProbe: ¿el pool puede prestar una conexión que responde?"""
    try:
        # Por debajo del segundo que espera la probe por defecto: con la base
        # caída, mejor un 503 a tiempo que un timeout.
        with conexion.pool().connection(timeout=0.8) as cn:
            cn.execute("SELECT 1")
        return True
    except Exception as e:
        log("debug", f"db no responde: {e}")
        return False


def buscar_clientes(email):
    with conexion.pool().connection() as cn:
        if ESQUEMA >= 7:
            filas = cn.execute(
                "SELECT id, email, creado_en FROM clientes"
                " WHERE email_norm = lower(btrim(%s)) ORDER BY id", (email,)).fetchall()
        else:
            filas = cn.execute(
                "SELECT id, email, creado_en FROM clientes"
                " WHERE email = %s ORDER BY id", (email,)).fetchall()
    return [{"id": i, "email": e, "creado_en": c.isoformat()} for i, e, c in filas]


def crear_cliente(email):
    with conexion.pool().connection() as cn:
        if ESQUEMA >= 7:
            # Expand: escribe en las dos columnas, para que una 2.1.0 que siga
            # viva (el canary) encuentre `email` al día.
            fila = cn.execute(
                "INSERT INTO clientes (email, email_norm) VALUES (%s, lower(btrim(%s)))"
                " RETURNING id, creado_en", (email, email)).fetchone()
        else:
            fila = cn.execute(
                "INSERT INTO clientes (email) VALUES (%s) RETURNING id, creado_en",
                (email,)).fetchone()
    return {"id": fila[0], "email": email, "creado_en": fila[1].isoformat()}


# ───────────────────────────────────────────────────────────────── arranque lento
def arrancar():
    """Simula una aplicación que tarda en estar lista: eso justifica la startupProbe."""
    time.sleep(ARRANQUE_LENTO)
    for intento in range(30):
        try:
            preparar_db()
            break
        except Exception as e:
            log("warn", f"esperando a la base de datos ({intento + 1}/30): {e}")
            time.sleep(2)
    conexion.pool()
    LISTO.set()
    log("info", "api lista")


# ────────────────────────────────────────────────────────────────────── servidor
class Manejador(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, formato, *args):
        log("info", f"{self.address_string()} {formato % args}")

    def responder(self, codigo, cuerpo, tipo="application/json; charset=utf-8"):
        datos = cuerpo if isinstance(cuerpo, bytes) else cuerpo.encode()
        self.codigo = codigo
        self.send_response(codigo)
        self.send_header("Content-Type", tipo)
        self.send_header("Content-Length", str(len(datos)))
        self.end_headers()
        self.wfile.write(datos)

    def json(self, codigo, obj):
        self.responder(codigo, json.dumps(obj, ensure_ascii=False, indent=2))

    def contar(self, metodo, ruta):
        if ruta in RUTAS_SIN_CONTAR:
            return
        etiqueta = ruta if ruta in RUTAS or ruta in ("/", "/api", "/api/") else "otra"
        clave = (metodo, etiqueta, str(getattr(self, "codigo", 500)))
        with CANDADO:
            PETICIONES[clave] = PETICIONES.get(clave, 0) + 1

    def fallo_inyectado(self, ruta):
        """La 2.2.0-malo: un TASA_ERRORES de las peticiones de /api acaba en 500."""
        if TASA_ERRORES > 0 and ruta.startswith("/api/") and random.random() < TASA_ERRORES:
            with CANDADO:
                METRICAS["errores"] += 1
            self.json(500, {"error": "fallo interno", "version": VERSION})
            return True
        return False

    def do_GET(self):
        with CANDADO:
            METRICAS["peticiones"] += 1
        partes = urlsplit(self.path)
        ruta = partes.path
        try:
            if self.fallo_inyectado(ruta):
                pass
            elif ruta == "/healthz":
                self.json(200, {"estado": "vivo", "uptime": round(time.time() - INICIO, 1)})
            elif ruta == "/readyz":
                self.readyz()
            elif ruta == "/metrics":
                self.metricas()
            # Con y sin barra final: `location /api/` de nginx solo captura la
            # ruta con barra, así que desde `web` esta es la única forma de
            # llegar aquí. Sin `/api/` en la lista, el botón «Quién responde»
            # de la página contesta 404.
            elif ruta in ("/", "/api", "/api/"):
                self.json(200, {
                    "servicio": "api", "version": VERSION, "esquema": ESQUEMA,
                    "pod": os.environ.get("POD_NAME", socket.gethostname()),
                    "nodo": os.environ.get("NODE_NAME", "desconocido"),
                    "rutas": RUTAS,
                })
            elif ruta == "/api/productos":
                self.productos()
            elif ruta == "/api/visitas":
                self.json(200, {"visitas": int(cache.incr("tienda:visitas"))})
            elif ruta == "/api/quemar":
                fin = time.time() + 5
                while time.time() < fin:
                    pass
                self.json(200, {"quemado": "5s de CPU"})
            elif ruta == "/api/clientes":
                email = parse_qs(partes.query).get("email", [""])[0]
                if not email:
                    self.json(400, {"error": "falta ?email="})
                else:
                    self.json(200, {"clientes": buscar_clientes(email)})
            else:
                self.json(404, {"error": "no encontrado", "ruta": ruta})
        except Exception as e:
            self.error_interno(e)
        finally:
            self.contar("GET", ruta)

    def do_POST(self):
        with CANDADO:
            METRICAS["peticiones"] += 1
        ruta = urlsplit(self.path).path
        try:
            largo = int(self.headers.get("Content-Length") or 0)
            cuerpo = self.rfile.read(largo) if largo else b""
            if self.fallo_inyectado(ruta):
                pass
            elif ruta == "/api/clientes":
                # El correo se guarda tal cual llega, con sus mayúsculas y sus
                # espacios: es lo que `email_norm` viene a arreglar.
                try:
                    email = str(json.loads(cuerpo or b"{}").get("email", ""))
                except (ValueError, AttributeError):
                    email = ""
                if not email.strip():
                    self.json(400, {"error": 'el cuerpo tiene que ser {"email": "..."}'})
                else:
                    self.json(201, crear_cliente(email))
            else:
                self.json(404, {"error": "no encontrado", "ruta": ruta})
        except Exception as e:
            self.error_interno(e)
        finally:
            self.contar("POST", ruta)

    def error_interno(self, e):
        # Sin migraciones (el libro de Kubernetes no las aplica) no hay tabla
        # `clientes`: se dice qué falta en vez de soltar el error de SQL.
        if type(e).__name__ in ("UndefinedTable", "UndefinedColumn"):
            with CANDADO:
                METRICAS["errores"] += 1
            self.json(503, {"error": "el esquema de la base de datos no tiene lo que esta ruta necesita",
                            "detalle": str(e).splitlines()[0],
                            "arreglo": "aplica las migraciones: migrate up"})
            return
        with CANDADO:
            METRICAS["errores"] += 1
        log("error", f"error en {self.command} {self.path}: {e}")
        self.json(500, {"error": str(e)})

    def readyz(self):
        if not LISTO.is_set():
            self.json(503, {"estado": "arrancando"})
            return
        estado = {"db": db_viva(), "cache": False}
        try:
            estado["cache"] = cache.ping()
        except Exception:
            pass
        listo = all(estado.values())
        self.json(200 if listo else 503, {"estado": "listo" if listo else "degradado", **estado})

    def productos(self):
        clave = "tienda:productos"
        try:
            guardado = cache.get(clave)
        except Exception:
            guardado = None
        if guardado:
            with CANDADO:
                METRICAS["cache_hits"] += 1
            log("debug", "productos: desde la cache")
            self.responder(200, guardado)
            return
        with CANDADO:
            METRICAS["cache_misses"] += 1
        datos = json.dumps({"origen": "db", "productos": leer_productos()},
                           ensure_ascii=False, indent=2)
        try:
            cache.set(clave, datos, ttl=30)
        except Exception:
            pass
        self.responder(200, datos)

    def metricas(self):
        with CANDADO:
            m = dict(METRICAS)
            peticiones = dict(PETICIONES)
        texto = (
            "# HELP api_peticiones_total Peticiones HTTP atendidas.\n"
            "# TYPE api_peticiones_total counter\n"
            f"api_peticiones_total {m['peticiones']}\n"
            "# HELP api_errores_total Peticiones que terminaron en error.\n"
            "# TYPE api_errores_total counter\n"
            f"api_errores_total {m['errores']}\n"
            "# HELP api_cache_hits_total Respuestas servidas desde la cache.\n"
            "# TYPE api_cache_hits_total counter\n"
            f"api_cache_hits_total {m['cache_hits']}\n"
            "# HELP api_cache_misses_total Respuestas que tuvieron que ir a la base.\n"
            "# TYPE api_cache_misses_total counter\n"
            f"api_cache_misses_total {m['cache_misses']}\n"
            "# HELP api_uptime_segundos Segundos desde el arranque del proceso.\n"
            "# TYPE api_uptime_segundos gauge\n"
            f"api_uptime_segundos {round(time.time() - INICIO, 1)}\n"
            # La métrica que lee el AnalysisTemplate del despliegue progresivo,
            # con el nombre y la etiqueta `code` de la convención de Prometheus.
            "# HELP http_requests_total Peticiones HTTP atendidas, sin las probes ni /metrics.\n"
            "# TYPE http_requests_total counter\n"
        )
        for (metodo, ruta, codigo), n in sorted(peticiones.items()):
            texto += f'http_requests_total{{method="{metodo}",path="{ruta}",code="{codigo}"}} {n}\n'
        self.responder(200, texto, "text/plain; version=0.0.4; charset=utf-8")


if __name__ == "__main__":
    if sys.argv[1:2] == ["migrate"]:
        sys.exit(migrar.main(sys.argv[2:]))
    threading.Thread(target=arrancar, daemon=True).start()
    log("info", f"api {VERSION} (esquema {ESQUEMA}) escuchando en :{PUERTO}")
    ThreadingHTTPServer(("", PUERTO), Manejador).serve_forever()
