# binlog-server image for the soak topology: build from this checkout so the
# soak always exercises the tree under test.
ARG GO_IMAGE=golang:1.26-bookworm
FROM ${GO_IMAGE} AS build
# Module proxy for go mod download (SOAK_GOPROXY in compose; proxy.golang.org
# is unreachable from some build networks and the step then hangs on timeouts).
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/binlog-server ./cmd/binlog-server \
 && CGO_ENABLED=0 go build -o /out/migrate ./cmd/migrate

FROM debian:bookworm-slim
RUN apt-get update -qq \
 && apt-get install -y -qq ca-certificates curl >/dev/null \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/binlog-server /out/migrate /usr/local/bin/
ENTRYPOINT ["binlog-server"]
CMD ["--config", "/etc/binlog-server/config.yaml"]
