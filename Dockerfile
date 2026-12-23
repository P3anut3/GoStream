FROM node:24-bookworm-slim AS frontend
WORKDIR /frontend
COPY frontend/package.json frontend/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY frontend/ ./
RUN npm run build

FROM golang:1.27.1-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/gostream ./cmd/server \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/gostream-worker ./cmd/worker \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/gostream-cleanup-uploads ./cmd/cleanup-uploads \
    && CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/gostream-copy-media ./cmd/copy-media

# Optional Linux verification target; the final runtime does not depend on it.
FROM builder AS checks
RUN go vet ./... && go test -race ./...

FROM debian:bookworm-slim

RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates tzdata curl \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
# --chown on every COPY: a chown afterwards would store all the programs in the image a second time.
COPY --chown=10001:10001 --from=builder /out/gostream ./gostream
# The worker shares this image; Compose starts it with its own entrypoint.
COPY --chown=10001:10001 --from=builder /out/gostream-worker ./gostream-worker
# The upload cleanup runs on demand in the API container (docker compose exec api
# /app/gostream-cleanup-uploads), with the API's configuration. gostream-copy-media runs once, to copy
# the files from before the object storage out of the uploads volume.
COPY --chown=10001:10001 --from=builder /out/gostream-cleanup-uploads ./gostream-cleanup-uploads
COPY --chown=10001:10001 --from=builder /out/gostream-copy-media ./gostream-copy-media
COPY --chown=10001:10001 --from=frontend /web/dist/ ./web/dist/
COPY --chown=10001:10001 internal/config/config.yaml ./internal/config/config.yaml

RUN mkdir -p uploads/videos uploads/covers uploads/chunks \
    && chown 10001:10001 . \
    && chown -R 10001:10001 uploads

ENV GIN_MODE=release \
    TZ=Asia/Shanghai \
    GOSTREAM_HTTP_ADDR=0.0.0.0:8080

USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/app/gostream"]
