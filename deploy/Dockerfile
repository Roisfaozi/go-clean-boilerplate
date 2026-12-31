# Stage 1: Builder
FROM golang:1.27.5-alpine AS builder

RUN apk add --no-cache git ca-certificates

WORKDIR /app

# Cache Go modules
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build static Linux binary
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o main ./cmd/api

# Stage 2: Runner
FROM alpine:3.21

RUN apk --no-cache add ca-certificates tzdata

RUN adduser -D -u 1000 appuser

WORKDIR /app

COPY --from=builder /app/main ./main
COPY --from=builder /app/db/migrations ./db/migrations
COPY --from=builder /app/internal/config/casbin_model.conf ./internal/config/casbin_model.conf

RUN chown -R appuser:appuser /app

USER appuser

ENV TZ=Asia/Jakarta

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget --no-verbose --tries=1 --spider http://localhost:8080/api/v1/health/ready || exit 1

CMD ["./main"]
