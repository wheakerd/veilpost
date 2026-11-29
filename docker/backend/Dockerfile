# syntax=docker/dockerfile:1
# The backend image of the development stack and of the production release.
# Build stages run on the build platform and cross-compile, so
# multi-architecture release builds need no emulation.
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.4-alpine3.24@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /app
COPY app/backend/go.mod app/backend/go.sum ./
RUN --mount=type=cache,id=veilpost-modules,target=/go/pkg/mod,from=gomodcache \
    GODEBUG=http2client=0 go mod download && go mod verify
COPY app/backend/ ./
RUN --mount=type=cache,id=veilpost-modules,target=/go/pkg/mod,from=gomodcache --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=readonly -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/veilpost-api ./cmd/api

# Account files, CA certificates and the data directory, prepared without
# running anything on the target architecture.
FROM --platform=$BUILDPLATFORM docker.io/library/alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS rootfs
RUN apk add --no-cache ca-certificates && \
    addgroup -g 1000 app && adduser -D -H -h /data -s /sbin/nologin -u 1000 -G app app && \
    mkdir -p /out/data

FROM docker.io/library/alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
COPY --from=rootfs /etc/passwd /etc/group /etc/
COPY --from=rootfs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=rootfs --chown=1000:1000 --chmod=700 /out/data /data
COPY --from=build /out/veilpost-api /usr/local/bin/veilpost-api
USER 1000:1000
ENV VPN_HTTP_ADDR=0.0.0.0:8080 VPN_DATA_DIR=/data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/veilpost-api"]
