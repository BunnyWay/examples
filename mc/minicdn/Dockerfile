# minicdn: one image for every instance. nginx serves the traffic; the
# minicdn binary (PID 1) runs it, keeps its configuration in sync with the
# database and serves the admin UI and API. Build from this folder:
#   docker build -t minicdn .

FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/minicdn ./cmd/minicdn

FROM nginx:1.30-alpine
# The CA bundle verifies HTTPS origins, the database and the ACME CA.
RUN apk add --no-cache ca-certificates
COPY --from=build /out/minicdn /usr/local/bin/minicdn

# Two persistent volumes: releases + agent state, and the nginx cache.
VOLUME ["/data/conf", "/data/cache"]
# 80/443: traffic. 8443: admin UI and API over HTTPS. 9180: health checks.
EXPOSE 80 443 8443 9180

# The binary starts nginx itself and turns SIGTERM into a graceful nginx
# shutdown (the nginx image's default stop signal is SIGQUIT).
STOPSIGNAL SIGTERM
# Healthy means nginx is serving; it deliberately ignores the database.
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s \
    CMD wget -q -O /dev/null http://127.0.0.1:9180/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/minicdn"]
CMD []
