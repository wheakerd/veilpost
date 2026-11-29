# syntax=docker/dockerfile:1
# The production proxy: Caddy with the frontend build. Caddy starts with
# only its admin API (bootstrap.json); the backend pushes the full
# configuration. Build stages run on the build platform, so
# multi-architecture release builds need no emulation.
FROM --platform=$BUILDPLATFORM docker.io/oven/bun:1.4.4-alpine@sha256:4cf82f5686b196504fe119db3fcd9185b191f82ece82c40680e597228ec6070a AS bun

FROM --platform=$BUILDPLATFORM docker.io/library/node:26.13.1-alpine3.24@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS frontend
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
ENV BUN_INSTALL_CACHE_DIR=/tmp/bun-cache
WORKDIR /app/frontend
COPY app/frontend/package.json app/frontend/bun.lock ./
RUN bun install --frozen-lockfile
COPY app/frontend/ ./
# Rsbuild writes to ../../dist/frontend, that is /dist/frontend.
RUN bun run build && test -f /dist/frontend/index.html

FROM --platform=$BUILDPLATFORM docker.io/library/alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS rootfs
RUN mkdir -p /out/data/caddy /out/config/caddy

FROM docker.io/library/caddy:2.11.9-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0
# Caddy runs unprivileged; its data volume keeps the internal CA.
COPY --from=rootfs --chown=1000:1000 --chmod=700 /out/data /data
COPY --from=rootfs --chown=1000:1000 --chmod=700 /out/config /config
COPY docker/proxy/bootstrap.json /etc/caddy/bootstrap.json
COPY --from=frontend /dist/frontend/ /srv/
USER 1000:1000
EXPOSE 8443
CMD ["caddy", "run", "--config", "/etc/caddy/bootstrap.json"]
