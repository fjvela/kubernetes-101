"""
migrate — la herramienta de migraciones que viaja dentro de la imagen de `api`.

  migrate up        aplica lo que falte, en orden
  migrate version   dice en qué versión está la base de datos

Los ficheros son `migrations/NNNN_nombre.up.sql`, numerados. La imagen lleva
los de su versión y ninguno más: la 2.1.0 llega hasta el 0006 y la 2.2.0 trae
además el 0007. La base de datos apunta por dónde va en `schema_migrations`,
una sola fila con `version` y `dirty`, el mismo formato que golang-migrate.

Lo que hace que se pueda poner en un hook que corre una y otra vez:

- Es idempotente: lo ya aplicado no se vuelve a aplicar, y la décima ejecución
  termina enseguida con código 0.
- Dos ejecuciones a la vez no pisan una a la otra: la segunda espera al
  bloqueo de la primera (`pg_advisory_lock`) y luego ya no encuentra nada.
- Si la base de datos va por delante de lo que conoce la imagen, se niega a
  seguir: una migración aplicada que no sabe deshacer no la toca nadie.
- Una migración que empieza por `-- migrate:no-transaction` (un CREATE INDEX
  CONCURRENTLY) se aplica fuera de transacción, con `dirty` a true mientras
  dura. Si se corta a medias, la siguiente ejecución lo ve y se para.
"""
import os
import re
import sys

import conexion

DIRECTORIO = os.path.join(os.path.dirname(os.path.abspath(__file__)), "migrations")
PATRON = re.compile(r"^(\d{4})_[a-z0-9_]+\.up\.sql$")
SIN_TRANSACCION = "-- migrate:no-transaction"

# Cualquier número fijo vale, con tal de que todas las ejecuciones usen el
# mismo. Este es «tienda» en ASCII.
CLAVE_BLOQUEO = 0x7469656E6461


def migraciones():
    """[(número, ruta)] ordenadas, de los ficheros que trae esta imagen."""
    encontradas = []
    for nombre in sorted(os.listdir(DIRECTORIO)):
        m = PATRON.match(nombre)
        if m:
            encontradas.append((int(m.group(1)), os.path.join(DIRECTORIO, nombre)))
    return encontradas


def ultima_conocida():
    lista = migraciones()
    return lista[-1][0] if lista else 0


def _estado(cn, crear=True):
    if crear:
        cn.execute(
            "CREATE TABLE IF NOT EXISTS schema_migrations ("
            "  version BIGINT NOT NULL,"
            "  dirty BOOLEAN NOT NULL)"
        )
    elif cn.execute("SELECT to_regclass('schema_migrations')").fetchone()[0] is None:
        return (0, False)
    fila = cn.execute("SELECT version, dirty FROM schema_migrations").fetchone()
    return (fila[0], fila[1]) if fila else (0, False)


def _apuntar(cn, version, dirty):
    cn.execute("DELETE FROM schema_migrations")
    cn.execute("INSERT INTO schema_migrations (version, dirty) VALUES (%s, %s)",
               (version, dirty))


def up():
    pendientes_imagen = migraciones()
    conocida = ultima_conocida()
    with conexion.directa(autocommit=True) as cn:
        print(f"migrate: esperando el bloqueo de migraciones en {conexion.DB_HOST}", flush=True)
        cn.execute("SELECT pg_advisory_lock(%s)", (CLAVE_BLOQUEO,))
        try:
            actual, sucia = _estado(cn)
            if sucia:
                print(f"migrate: la migración {actual:04d} quedó a medias (dirty). "
                      "Revisa la base de datos a mano y corrige schema_migrations antes de seguir.",
                      file=sys.stderr, flush=True)
                return 1
            if actual > conocida:
                print(f"migrate: la base de datos está en la versión {actual} y esta imagen "
                      f"solo conoce hasta la {conocida}. No sé deshacer lo que no conozco: "
                      "me niego a seguir.", file=sys.stderr, flush=True)
                return 1
            pendientes = [(n, ruta) for n, ruta in pendientes_imagen if n > actual]
            if not pendientes:
                print(f"migrate: el esquema ya está en {actual}, nada que migrar", flush=True)
                return 0
            for numero, ruta in pendientes:
                with open(ruta, encoding="utf-8") as f:
                    sql = f.read()
                nombre = os.path.basename(ruta)
                if sql.lstrip().startswith(SIN_TRANSACCION):
                    with cn.transaction():
                        _apuntar(cn, numero, True)
                    cn.execute(sql)
                    with cn.transaction():
                        _apuntar(cn, numero, False)
                    print(f"migrate: {nombre} aplicada (sin transacción)", flush=True)
                else:
                    with cn.transaction():
                        cn.execute(sql)
                        _apuntar(cn, numero, False)
                    print(f"migrate: {nombre} aplicada", flush=True)
            print(f"migrate: el esquema queda en {pendientes[-1][0]}", flush=True)
            return 0
        finally:
            cn.execute("SELECT pg_advisory_unlock(%s)", (CLAVE_BLOQUEO,))


def version():
    with conexion.directa(autocommit=True) as cn:
        actual, sucia = _estado(cn, crear=False)
    print(f"{actual}{' (dirty)' if sucia else ''}")
    return 0


def main(argumentos):
    orden = argumentos[0] if argumentos else ""
    if orden not in ("up", "version"):
        print("uso: migrate up | migrate version", file=sys.stderr)
        return 2
    try:
        return up() if orden == "up" else version()
    except Exception as e:  # psycopg.Error, o la base que no contesta
        print(f"migrate: {type(e).__name__}: {e}", file=sys.stderr, flush=True)
        return 1
