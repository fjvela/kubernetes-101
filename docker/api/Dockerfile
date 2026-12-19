# api — backend de la tienda
FROM python:3.14-alpine

# Lo que distingue una versión de otra. Los valores por defecto son los de la
# 2.1.0, la del libro de Kubernetes: `./build.sh` y `docker compose` construyen
# esa sin pasar nada. El workflow de imágenes pasa el resto.
#   ESQUEMA       la última migración que lleva dentro (2.1.0: 6; 2.2.x: 7)
#   TASA_ERRORES  la parte de peticiones de /api que acaba en 500 (2.2.0-malo)
ARG APP_VERSION=2.1.0
ARG ESQUEMA=6
ARG TASA_ERRORES=0

# Usuario sin privilegios: el securityContext del libro exige runAsNonRoot,
# y el kubelet necesita un UID numérico para poder comprobarlo.
RUN addgroup -g 30001 -S tienda && adduser -u 30001 -S -G tienda tienda

WORKDIR /app

COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt

COPY app/ ./

# La imagen lleva las migraciones de su versión y ninguna más: es lo que hace
# que una 2.1.0 se niegue a migrar una base que ya está en la 7.
# Y `args: ["migrate", "up"]` en un Job sustituye al CMD, así que tiene que
# haber un ejecutable que se llame `migrate` en el PATH.
RUN python -c "import os, sys; d = 'migrations'; [os.remove(os.path.join(d, f)) for f in os.listdir(d) if f[:4].isdigit() and int(f[:4]) > int(sys.argv[1])]" "${ESQUEMA}" \
 && ls migrations \
 && printf '#!/bin/sh\nexec python /app/main.py migrate "$@"\n' > /usr/local/bin/migrate \
 && chmod 755 /usr/local/bin/migrate

USER 30001
EXPOSE 8080

# Sin bytecode: con readOnlyRootFilesystem no hay dónde escribirlo.
ENV APP_PORT=8080 \
    APP_VERSION=${APP_VERSION} \
    TASA_ERRORES=${TASA_ERRORES} \
    PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1

CMD ["python", "main.py"]
