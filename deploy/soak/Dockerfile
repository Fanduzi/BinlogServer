# binlog-server image for the soak topology: build from this checkout so the
# soak always exercises the tree under test.
ARG GO_IMAGE=golang:1.26-bookworm
FROM ${GO_IMAGE} AS build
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
