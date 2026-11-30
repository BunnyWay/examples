# Demo origin server for local experiments. Build from this folder:
#   docker build -f deploy/demo-origin/Dockerfile .

FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/demo-origin ./cmd/demo-origin
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/demo-origin ./cmd/demo-origin

FROM scratch
COPY --from=build /out/demo-origin /demo-origin
EXPOSE 9000
ENTRYPOINT ["/demo-origin"]
