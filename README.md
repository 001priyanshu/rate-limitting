# Rate-Limited API Service

Small Go service: `POST /request` (persists to Postgres via an async queue), `GET /stats` (per-user counters), rate-limited per user via Redis.

## Run

```bash
docker compose up -d --build
curl -s http://localhost:8080/healthz
```

That brings up Postgres, Redis, and the app on `:8080`. Migrations run on boot.

Run locally instead:

```bash
docker compose up -d postgres redis
cp .env.example .env
export $(grep -v '^#' .env | xargs) && make run
```

## Configuration

- **Env** ([.env.example](.env.example)) — only secrets and endpoints (`DATABASE_URL`, `REDIS_*`, `APP_PORT`).
- **Code** ([internal/config/tuning.go](internal/config/tuning.go)) — everything else: per-route strategy + limits, async worker count, queue size, retries, shutdown timeout. Change it in code, review in a PR.

## Rate limiting

Each route picks its own strategy; both honour the 5-req/min spec cap:

| Route           | Strategy         | Budget    |
| ---             | ---              | ---       |
| `POST /request` | sliding window   | 5 / 60s   |
| `GET /stats`    | fixed window     | 5 / 60s   |

Three strategies ship ([internal/ratelimit/](internal/ratelimit/)) behind one `Limiter` interface — sliding window, fixed window, token bucket. Each is a single atomic Lua script so concurrent clients can't over-consume. Swap strategies or budgets per route by editing `RateLimits` in [tuning.go](internal/config/tuning.go).

## Design decisions

- **Pluggable strategy, per route.** `ratelimit.Limiter` is an interface; `NewLimiter(strategy, ...)` is the factory. The middleware only depends on a narrow `Allower` shape, so routes can mix strategies freely without the middleware knowing about any of them.
- **Atomicity in Redis, not in Go.** Each strategy is a single Lua script that does read-modify-write server-side. That is what makes the limit exact under parallel clients across many app instances — `sync.Mutex` on one process would not be enough.
- **Async write queue with retry.** `POST /request` returns `202` as soon as the task lands in a buffered channel; N worker goroutines drain it into Postgres with exponential-backoff retry. The hot path is decoupled from DB latency, and transient Postgres blips don't surface as 500s.
- **Concurrency primitives kept honest.** `sync.RWMutex` in the writer guards the close-vs-enqueue race (sending on a closed channel panics); `sync.WaitGroup` makes shutdown block until workers drain; `atomic` counters expose metrics without per-call locks.
- **Env holds secrets and endpoints only.** Tuning (strategies, limits, workers, queue size) lives in [internal/config/tuning.go](internal/config/tuning.go) as typed Go values — a deploy cannot silently drift these; changing them is a code review.
- **Boundary-only validation.** Handlers validate the wire; service/repo trust their inputs. No defensive checks for states that cannot happen.
- **Graceful shutdown.** On `SIGTERM` the HTTP listener stops first, then the writer queue drains, then DB/Redis close — bounded by `ShutdownTimeout`.
- **Layered, SOLID-ish structure.** Handler → Service → {Limiter, Repository, Queue}. Repository is an interface so tests can mock Postgres; same pattern makes swapping pgx for another driver a contained change.

## API

All rate-limited responses include `X-RateLimit-Limit`, `X-RateLimit-Remaining`, and `Retry-After` (on 429).

### `POST /request`

```bash
curl -i -X POST http://localhost:8080/request \
  -H "Content-Type: application/json" \
  -d '{"user_id":"alice","payload":{"message":"hello"}}'
```

Returns `202 Accepted` (write is queued). `429` when over limit.

### `GET /stats`

```bash
curl -s "http://localhost:8080/stats?user_id=alice" | jq
```

```json
{
  "user_id": "alice",
  "strategy": "sliding_window",
  "total_requests": 12,
  "requests_last_minute": 3,
  "current_limit": 5,
  "current_limit_remaining": 1,
  "window_seconds": 60,
  "generated_at": "2026-04-21T10:00:00Z"
}
```

### Try the limit

```bash
for i in $(seq 1 7); do
  curl -s -o /dev/null -w "req=$i status=%{http_code} remaining=%header{X-RateLimit-Remaining}\n" \
    -X POST http://localhost:8080/request \
    -H "Content-Type: application/json" \
    -d '{"user_id":"alice","payload":{"i":'"$i"'}}'
done
```

First 5 return 202, last 2 return 429.

### Concurrency check

20 parallel calls, same user — exactly 5 get through:

```bash
seq 1 20 | xargs -n1 -P20 -I{} curl -s -o /dev/null -w "%{http_code}\n" \
  -X POST http://localhost:8080/request \
  -H "Content-Type: application/json" \
  -d '{"user_id":"bob","payload":{"i":{}}}' | sort | uniq -c
```

## End-to-end tests

Against a running stack:

```bash
make test-e2e
# or: BASE_URL=http://localhost:8080 bash scripts/test_api.sh
```

The script in [scripts/test_api.sh](scripts/test_api.sh) asserts, with live ✓/✗ output per check:

1. `GET /healthz` returns 200
2. `POST /request` happy path → 202 with correct `X-RateLimit-*` headers
3. 5 writes succeed, 6th + 7th return 429
4. 429 body carries `Retry-After` and `{"error":"rate limit exceeded"}`
5. **Concurrency** — 20 parallel writes for one user yield exactly 5×202 + 15×429
6. **Isolation** — exhausting user A does not affect user B
7. `GET /stats` returns `total_requests`, `requests_last_minute`, `current_limit_remaining`
8. Missing `user_id` on `POST /request` returns 400
9. Missing `user_id` on `GET /stats` returns 400
10. `/stats` reports the write-path strategy (`sliding_window`)

The script uses fresh per-run user ids so repeated runs don't contaminate each other, and exits non-zero if any assertion fails.

Sample output:

```
▶ POST /request rate limit (5 allowed → 429 thereafter)
    status codes in order: 202 202 202 202 202 429 429
  ✓ exactly 5×202 + 2×429

▶ concurrent: 20 parallel → exactly 5 accepted
    202=5  429=15
  ✓ exactly 5 succeeded under 20-way concurrency

 10 passed  /  0 failed
```

## Layout

```
cmd/server/          entrypoint, wiring, graceful shutdown
internal/
  api/               handlers, router, DTOs
  config/            env (secrets) + tuning (code)
  middleware/        RateLimit middleware + user-id extractors
  ratelimit/         Limiter interface + 3 strategies
  queue/             async writer: channel + workers + retry
  repository/        Postgres (pgx)
  service/           orchestration
  migrations/        embedded SQL, applied on boot
```

## What I'd improve with more time

- **Auth.** `user_id` is trusted from the request body today. Swap for a signed JWT / API key and derive `user_id` from the verified token — never from the client.
- **Durable write queue.** The in-memory channel loses pending writes on crash. Replace with a Postgres outbox table (insert-then-publish) or a managed queue (SQS, Kafka, NATS JetStream) for at-least-once delivery.
- **Idempotency.** Accept an `Idempotency-Key` header; dedupe in a small Redis or Postgres table so retried clients can't double-write.
- **Fresher `requests_last_minute`.** Today it reads from Postgres and lags by the async queue depth. Serve it from the limiter (sliding-window `ZCARD`) for a live count, falling back to Postgres for longer horizons.
- **Redis HA.** A single Redis is a SPOF. Move to Redis Sentinel or Cluster and add a fail-open/fail-closed policy with timeouts on `limiter.Allow`.
- **Observability.** Prometheus metrics (request count by status + strategy, queue depth, retry count, p50/p99 handler latency) and OpenTelemetry traces across the middleware → service → queue → repo path.
- **Tests.** Unit tests for each limiter against [miniredis](https://github.com/alicebob/miniredis), repo tests against a throwaway Postgres (testcontainers-go), and an integration test that fires 100 parallel `POST /request` calls and asserts exactly 5 succeed.
- **Schema migrations.** `CREATE IF NOT EXISTS` is fine for bootstrap; swap in `golang-migrate` or `goose` once the schema evolves.
- **Rate-limit key flexibility.** Key is `user_id` today. Generalise to a `KeyFunc` so the same middleware can limit by IP, API key, or route-specific composites.
- **Cloud deploy.** Ship to Azure Container Apps (app), Azure Database for PostgreSQL Flexible Server (Postgres), and Azure Cache for Redis (Redis) — or the equivalent Upstash/Fly.io combo for faster iteration.
