# web 1.5.0 — la misma web, sobre una base con vulnerabilidades conocidas.
#
# La pide el capítulo de cadena de suministro del libro de GitOps: `trivy image
# tienda/web:1.5.0` tiene que dar cientos de hallazgos sobre Debian 12.8, y los
# mismos cada vez. Por eso la base va fijada por digest a una versión vieja
# (nginx-unprivileged 1.27.2, Debian 12.8) y este Dockerfile vive fuera de
# docker/web/: Dependabot no mira subcarpetas, y una base actualizada dejaría
# el ejemplo sin nada que enseñar. No la uses para otra cosa.
#
# Se construye con el contexto de docker/web:
#   docker build -f web/con-cve/Dockerfile -t tienda/web:1.5.0 web
FROM nginxinc/nginx-unprivileged:1.27.2-bookworm@sha256:890b8283159ff3eec13ee426a2cd79d5a7d7a300457074970ea14c75865dc39c

COPY nginx.conf /etc/nginx/templates/default.conf.template
COPY html/ /usr/share/nginx/html/

ENV API_URL=http://api:8080

USER 101
EXPOSE 8080
