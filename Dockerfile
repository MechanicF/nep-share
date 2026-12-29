# Frontend build stage: the panel UI is embedded into the Go binary
# (web/embed.go), so build it here instead of relying on committed build
# artifacts in web/static/app. Node 22.16.0 matches the CI workflow.
FROM node:22.16.0-alpine@sha256:41e4389f3d988d2ed55392df4db1420ad048ae53324a8e2b7c6d19508288107e AS frontend

WORKDIR /app/ui
COPY ui/package.json ui/package-lock.json ./
RUN npm ci
COPY ui/ ./
RUN npx vite build

# Build stage
FROM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Overwrite the committed UI artifacts with the freshly built ones so a
# stale web/static/app can never silently ship in the image.
COPY --from=frontend /app/web/static/app ./web/static/app
ARG VERSION=v1.9.3-nep.32-rc10
# Fail the build if VERSION is empty/malformed or the linked binary does
# not report it back: a silently stale appVersion breaks upgrade checks
# and makes production forensics lie about what is running.
RUN case "${VERSION}" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "invalid VERSION: ${VERSION}" >&2; exit 1;; esac && \
    CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -X main.appVersion=${VERSION}" -o meridian ./cmd/yundu && \
    test "$(./meridian --version)" = "${VERSION}"

# Runtime stage
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

RUN apk add --no-cache ca-certificates libcap su-exec tzdata

WORKDIR /app
RUN addgroup -S meridian && \
    adduser -S -D -H -u 10001 -G meridian meridian && \
    mkdir -p /app/data && \
    chown meridian:meridian /app/data && \
    chmod 0700 /app/data
COPY --from=builder --chown=root:root --chmod=0555 /app/meridian /app/meridian
COPY --chown=root:root --chmod=0555 docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN setcap cap_net_bind_service=+ep /app/meridian && \
    getcap /app/meridian | grep -Fq 'cap_net_bind_service=ep'

EXPOSE 9090

ENV PORT=9090
ENV DB_PATH=/app/data/meridian.db

VOLUME ["/app/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/app/meridian", "--healthcheck"]

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["./meridian"]
