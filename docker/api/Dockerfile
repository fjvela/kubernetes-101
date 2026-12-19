# api — backend de la tienda. El Dockerfile del capítulo de Contenedores del
# libro, con lo que hace falta para sacar varias versiones del mismo código.
#
# Lo que distingue una versión de otra. Los valores por defecto son los de la
# 2.1.0, la del libro de Kubernetes: `./build.sh` y `docker compose` construyen
# esa sin pasar nada. El workflow de imágenes pasa el resto.
#   APP_VERSION   la versión que dice ser
#   ESQUEMA       la última migración que lleva dentro (2.1.0: 6; 2.2.x: 7)
#   TASA_ERRORES  la parte de peticiones de /api que acaba en 500 (2.2.0-malo)

# Stage 1: construir. Aquí sí hacen falta compilador y dependencias.
FROM golang:1.27.5 AS build
WORKDIR /src

# Primero lo que menos cambia: las dependencias se bajan en una capa que solo
# se rehace cuando cambia go.sum.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# La imagen lleva las migraciones de su versión y ninguna más: es lo que hace
# que una 2.1.0 se niegue a migrar una base que ya está en la 7. Se borran
# antes de compilar porque el binario las lleva dentro.
ARG ESQUEMA=6
RUN for f in migrations/*.up.sql; do \
      n=$(basename "$f" | cut -c1-4); \
      if [ "$n" -gt "$ESQUEMA" ]; then rm "$f"; fi; \
    done \
 && ls migrations

# Sin CGO_ENABLED=0 el binario queda enlazado contra la libc de este stage y
# no arranca en distroless/static, que no la trae.
ARG APP_VERSION=2.1.0
ARG TASA_ERRORES=0
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${APP_VERSION} -X main.tasaErrores=${TASA_ERRORES}" \
      -o /api ./cmd/api

# Stage 2: el que se despliega. Solo el binario, y sin root.
FROM gcr.io/distroless/static
COPY --from=build /api /api
USER 10001
EXPOSE 8080
# `args: ["migrate", "up"]` en un Job se suma al ENTRYPOINT: /api migrate up.
ENTRYPOINT ["/api"]
