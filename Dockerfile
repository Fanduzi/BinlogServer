# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
ARG GOPROXY

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY migrations/ ./migrations/

# Preserve Go symbol tables (-w without -s, matching .goreleaser.yml) so
# binary scanners (govulncheck -mode=binary, Trivy) remain accurate.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath \
      -ldflags "-w -X 'binlog_server/cmd/binlog-server/cmd.buildVersion=${VERSION}' -X 'binlog_server/cmd/binlog-server/cmd.buildCommit=${COMMIT}' -X 'binlog_server/cmd/binlog-server/cmd.buildDate=${BUILD_DATE}'" \
      -o /out/binlog-server ./cmd/binlog-server && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath -ldflags "-w" \
      -o /out/migrate ./cmd/migrate

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -g 1000 -S binlog && \
    adduser -u 1000 -S -G binlog binlog && \
    mkdir -p /var/lib/binlog-server /app/migrations && \
    chown -R binlog:binlog /var/lib/binlog-server /app

COPY --from=builder /out/binlog-server /usr/local/bin/binlog-server
COPY --from=builder /out/migrate /usr/local/bin/migrate
COPY --from=builder --chown=binlog:binlog /src/migrations /app/migrations

WORKDIR /app
USER binlog

EXPOSE 8080

HEALTHCHECK --interval=10s --timeout=3s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/binlog-server"]
