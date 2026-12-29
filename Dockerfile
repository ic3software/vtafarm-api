# ── Stage 1: build ────────────────────────────────────────────────────────────
FROM golang:1.27.5-alpine3.24 AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/bin/api    ./main.go && \
    CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/bin/enroll ./cmd/enroll && \
    CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/bin/backup-cleanup ./cmd/backup-cleanup && \
    CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /app/bin/placement-worker ./cmd/placement-worker

# ── Stage 2: runtime ──────────────────────────────────────────────────────────
FROM alpine:3.23

WORKDIR /app

COPY --from=builder /app/bin/api    .
COPY --from=builder /app/bin/enroll .
COPY --from=builder /app/bin/placement-worker .
COPY --from=builder /app/bin/backup-cleanup .
COPY --from=builder /app/migrations ./migrations

EXPOSE 8080

CMD ["./api"]
