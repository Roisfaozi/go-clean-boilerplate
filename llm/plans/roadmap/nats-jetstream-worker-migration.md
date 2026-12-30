# Migration Plan: `hibiken/asynq` to NATS JetStream + `gocron/v2`

## 1. Goal & Scope

Replace `github.com/hibiken/asynq` completely with **`github.com/nats-io/nats.go/jetstream`** (message queue, weighted priority consumers, retry backoff, dead-letter stream, unique deduplication via JetStream KV) and **`github.com/go-co-op/gocron/v2`** (periodic cron scheduler).

Redis remains dedicated to all 9 non-worker subsystems: auth sessions, atomic Lua token rotation, rate limiting, HTTP idempotency, tenant/API-key cache, Casbin watcher, WebSocket Pub/Sub/presence/tickets, TUS upload dedupe, and email/webhook handler `SETNX` dedupe.

## 2. Target Architecture

- **Stream `WORKER_JOBS`**: `WorkQueuePolicy`, `FileStorage`, `Duplicates: 2m`, subjects `worker.jobs.critical.*`, `worker.jobs.default.*`, `worker.jobs.low.*`.
- **Stream `WORKER_DLQ`**: `LimitsPolicy`, `MaxAge: 30d`, `FileStorage`, subjects `worker.dlq.critical.*`, `worker.dlq.default.*`, `worker.dlq.low.*`.
- **KV Bucket `WORKER_UNIQUE`**: Atomic CAS deduplication keys for `tasks.Unique(ttl)`.
- **Broker-Agnostic Task Contract**: `internal/worker/tasks/task.go` defines `Task`, `Option`, `TaskOptions`, `Queue`, `MaxRetry`, `Unique`, and `TaskID`.
- **Consumers**: Weighted concurrency pools (`critical: 6`, `default: 3`, `low: 1`) with Prometheus instrumentation via `InstrumentTaskHandler`, `NakWithDelay` exponential backoff retries, and dead-letter publishing on exhaustion.
- **Inspector**: `worker.NATSInspector` (`ListPendingTasks`, `ListArchivedTasks`).
- **Scheduler**: `gocron/v2` with explicit `Asia/Jakarta` timezone location and `tasks.Unique(ttl)` deduplication.
- **Shutdown Order (Fx LIFO)**: `HTTP Server -> Scheduler -> TaskProcessor -> Broadcaster / RateLimiter / WS / SSE -> NATS (Drain/Close) -> Redis -> SQL DB -> OTEL Tracer`.

## 3. Execution Stages

1. **Stage 0**: Feature branch `feat/nats-jetstream-worker` and durable plan file.
2. **Stage 1**: Go dependencies (`nats.go`, `gocron/v2`, `nats-server/v2`), `NATSConfig`, `internal/config/nats.go`, `.env.example`, and `Makefile`.
3. **Stage 2**: Broker-agnostic `tasks.Task` / `tasks.Option` and decoupling all 5 handlers in `internal/worker/handlers/`.
4. **Stage 3**: `topology.go`, `distributor.go`, `inspector.go`, `processor.go`, `scheduler.go`, and embedded NATS unit tests.
5. **Stage 4**: `audit_usecase.go`, mock regeneration (`make mocks`), Fx lifecycle wiring, and NATS health/readiness checks.
6. **Stage 5**: Docker Compose environments, Testcontainers NATS setup, E2E test server wiring, and integration test migration.
7. **Stage 6**: Remove `hibiken/asynq` (`go mod tidy`), sync docs/skills, and run full verification gate (`make guard`, `make lint`, `make test`, `make test-race`, `make test-integration`, `make test-e2e`, `go build`).
