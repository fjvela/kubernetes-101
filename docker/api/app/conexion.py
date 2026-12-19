"""
Cómo llega `api` a PostgreSQL: la configuración, una conexión suelta y el pool.

Las variables de siempre (`DB_HOST`, `DB_NAME`, `POSTGRES_USER`, `PGPASSWORD`)
y, detrás, las de libpq (`PGHOST`, `PGDATABASE`, `PGUSER`), que son las que
pone el Job de la migración.

`psycopg` se importa dentro de cada función: así el proceso arranca y contesta
a `/healthz` aunque la base de datos no exista todavía.
"""
import os


def _env(*nombres, defecto=""):
    for nombre in nombres:
        valor = os.environ.get(nombre)
        if valor:
            return valor
    return defecto


DB_HOST = _env("DB_HOST", "PGHOST", defecto="db")
DB_PORT = int(_env("DB_PORT", "PGPORT", defecto="5432"))
DB_NAME = _env("DB_NAME", "PGDATABASE", defecto="tienda")
DB_USER = _env("POSTGRES_USER", "DB_USER", "PGUSER", defecto="tienda")
DB_PASS = _env("PGPASSWORD", "DB_PASSWORD")

PARAMETROS = {
    "host": DB_HOST, "port": DB_PORT, "dbname": DB_NAME,
    "user": DB_USER, "password": DB_PASS, "connect_timeout": 3,
}


def directa(autocommit=False):
    """Una conexión nueva, para lo que no va por el pool: la migración y el arranque."""
    import psycopg

    return psycopg.connect(autocommit=autocommit, **PARAMETROS)


_pool = None


def pool():
    """El pool de `api`, abierto la primera vez que se pide.

    Se abre sin esperar a la base: si no contesta, el pool lo sigue intentando
    por detrás y `/readyz` dice que no mientras tanto. `check` prueba cada
    conexión antes de prestarla, así que una `db` que se cae se nota en la
    siguiente petición y no en la décima. Las conexiones que ya están abiertas
    sobreviven a un cambio de contraseña: PostgreSQL solo la comprueba al
    conectar.
    """
    global _pool
    if _pool is None:
        from psycopg_pool import ConnectionPool

        _pool = ConnectionPool(
            kwargs=PARAMETROS,
            min_size=1,
            max_size=int(_env("DB_POOL_MAX", defecto="5")),
            timeout=3,
            check=ConnectionPool.check_connection,
            open=False,
            name="api",
        )
        _pool.open(wait=False)
    return _pool
