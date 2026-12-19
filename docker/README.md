# docker — las cuatro imágenes propias

```bash
./build.sh                                   # construye tienda/web:1.4.2, etc.
./build.sh --kind                            # y las mete en el clúster de kind
REGISTRO=ghcr.io/TU-USUARIO ./build.sh --push
docker compose up --build                    # la tienda entera, sin Kubernetes
```

## docker o podman, da igual

El script llama a `docker` si lo encuentra y a `podman` si no. `MOTOR=podman
./build.sh` fuerza el motor cuando tienes los dos.

La diferencia que importa está en `--kind`. `kind load docker-image` va a buscar
la imagen al demonio de Docker, así que con podman no encuentra nada: el build
va bien, el `load` dice que sí, y los Pods se quedan en `ErrImageNeverPull` sin
que nada apunte a la causa. El camino portable es sacar la imagen a un tar y
cargar el tar, que es lo que hace el script:

```bash
podman save --format docker-archive -o web.tar tienda/web:1.4.2
kind load image-archive web.tar --name tienda
```

Y el clúster tiene que crearlo el mismo motor:
`KIND_EXPERIMENTAL_PROVIDER=podman kind create cluster`. Si construyes con
podman sobre un kind creado con docker, las imágenes acaban en el nodo
equivocado, que es decir en ninguno.

Fuera de Linux, antes de nada: `podman machine start`.

## Qué hay dentro

**`web`** parte de `nginx-unprivileged` y no del `nginx` oficial. La diferencia
importa: escucha en el 8080 y corre como usuario sin privilegios, que es lo que
pide el `securityContext` del libro. Con la imagen oficial, que quiere el puerto
80 y arranca como root, ese Deployment no levanta.

**`api`** está escrita en Go y se construye con el Dockerfile del capítulo de
Contenedores: dos stages, el segundo sobre `distroless/static`, sin shell y
con el usuario 10001. La única dependencia es `pgx`, el driver de PostgreSQL.
Con Redis habla implementando el protocolo a mano (son cuarenta líneas) para
no arrastrar otra. Al no haber shell, `kubectl exec` no abre nada: para mirar
dentro está `kubectl debug`. Expone:

| Ruta | Para qué |
|---|---|
| `/healthz` | ¿el proceso está vivo? No mira las dependencias. → `livenessProbe` |
| `/readyz` | ¿puede atender? Sí las mira. → `readinessProbe` |
| `/metrics` | contadores en formato Prometheus |
| `/api/productos` | lee de `db`, cachea 30 s en `cache` |
| `/api/visitas` | incrementa un contador en `cache` |
| `/api/quemar` | consume CPU 5 s, para ver escalar al HPA |

La separación entre `/healthz` y `/readyz` es deliberada y es la lección
entera del capítulo de probes: si la base de datos se cae, `api` deja de estar
*lista* pero sigue *viva*. Con una liveness que mirase la base de datos,
Kubernetes reiniciaría en bucle unos Pods que no tienen nada roto.

También arranca lento a propósito (`ARRANQUE_LENTO_SEGUNDOS`, 5 por defecto).
Por eso hay una `startupProbe`: sin ella, la liveness mataría el contenedor
antes de que llegue a levantar.

**`reports`** genera el CSV del informe nocturno. **`holgazan`** duerme.

## Las versiones del libro de GitOps

El segundo libro de la serie, *Entrega y gobierno del cambio en Kubernetes*,
necesita más versiones de `api` y una de `web`. Salen del mismo código, con
argumentos de construcción distintos, y las publica el mismo workflow
(`.github/workflows/imagenes.yaml`):

| Imagen | Qué cambia |
|---|---|
| `api:2.1.0` | La de este libro. Trae las migraciones hasta la `0006` |
| `api:2.2.0` | Trae la `0007` (`email_norm`), escribe el correo en las dos columnas y busca por la nueva |
| `api:2.2.0-malo` | La 2.2.0 con un 10 % de las peticiones de `/api` acabando en 500 (`TASA_ERRORES`) |
| `api:2.2.1`, `api:2.2.2` | La 2.2.0 con otro número: el arreglo que va hacia delante, y una para firmar |
| `web:1.5.0` | La misma `web` sobre una base vieja fijada por digest (Debian 12.8), para que un escáner tenga qué encontrar. `web/con-cve/Dockerfile` |

Lo que añaden a `api` no cambia nada de lo que usa este libro:

- **`migrate up`**, la herramienta de migraciones (`api migrate up`, en
  `cmd/api/migrate.go`). Aplica los ficheros de `migrations/` que la imagen
  lleva dentro del binario y apunta la versión en `schema_migrations`. Es
  idempotente, espera a un bloqueo de PostgreSQL si otra ejecución está a la
  vez, y se niega a seguir si la base va por delante de lo que la imagen
  conoce. Sin migraciones, `api` crea su tabla `productos` al arrancar, como
  siempre.
- **`http_requests_total`** en `/metrics`, con las etiquetas `method`, `path`
  y `code`, sin contar las probes ni `/metrics`. Los contadores de siempre
  siguen ahí.
- **Un pool de conexiones** (`pgxpool`). `/readyz` sigue diciendo que no
  en cuanto la base de datos deja de contestar.
- **`/api/clientes`**, `GET ?email=` y `POST {"email": "..."}`. Necesita las
  migraciones. Sin ellas contesta 503 y dice qué falta.
- **`LOG_LEVEL`**: `info` por defecto (lo de siempre), `debug` con lo que pasa
  por dentro, `warn` y `error` solo con los problemas.

Cada etiqueta se publica una vez: el workflow se salta las que ya están en
ghcr, porque reconstruir una cambia su digest. Para reconstruir una a
propósito, se lanza a mano con `forzar`.
