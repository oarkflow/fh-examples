# Production

A production-hardened HTTP service built from `fh.NewProduction` plus the reliability, edge-protection, and observability middlewares layered on top, each covering one operational concern:

| Order | Middleware | Concern |
|---|---|---|
| 1 | `mw/realip` | Resolves the real client IP from trusted proxies only (loopback here) |
| 2 | `mw/hostguard` | Rejects requests for hosts outside the allow-list |
| 3 | `mw/tracing` | Propagates/creates a trace ID for distributed tracing |
| 4 | `mw/requesthash` | Computes a stable per-request content hash |
| 5 | `mw/metrics` | RED metrics, exposed at `/_fh/metrics` |
| 6 | `mw/loadshed` | Sheds load past in-flight/goroutine ceilings before it reaches anything expensive |
| 7 | `mw/adaptiveconcurrency` | Dynamically tunes the concurrency limit to hit a target p50 latency |
| 8 | `mw/bulkhead` | Caps total concurrent requests so one slow dependency can't exhaust the whole process |
| 9 | `mw/retrybudget` | Bounds how many retries the service will *accept* in a window, protecting upstreams from retry storms |
| 10 | `mw/tenantlimit` | Caps concurrent in-flight requests per tenant |
| 11 | `mw/backpressure` | Queues excess work instead of dropping it, up to `MaxPending` |
| 12 | `mw/maintenance` | Global maintenance-mode switch with a bypass header for on-call |
| 13 | `mw/etag` | Conditional-GET support (`304`) for cacheable responses |
| 14 | `mw/slowlog` | Logs any request slower than the threshold |
| — | `fh-contrib/mw/jwt` | Verifies the bearer token (securetoken's HMAC-SHA256 `auth` purpose) and populates `fh.Principal`; used only on `/admin-only` |
| — | `mw/validate` | Validates the request body against a struct's `validate` tags before the handler runs |
| — | `mw/webhook` | Verifies an inbound webhook's HMAC signature before the handler runs |
| — | `mw/admin`, `mw/pprof` | Static-token-gated operational endpoints (queue inspection, runtime info, pprof) |

`fh.WithReliability` wires an in-memory journal, idempotency store, and queue (`pkg/storage/memory`) so `/jobs/email` can enqueue durably without an external broker.

## Run

```bash
go run .
```

The server listens on `:8080` and logs an `admin token: ...` line at startup (see below).

### Generate a test admin JWT

`main` signs one token on startup with `jwt.Sign` (fh-contrib) and prints it to the log — for illustration only, since a real deployment issues tokens from an identity provider:

```go
adminClaims := securetoken.NewAccessClaims("root", time.Hour)
adminClaims.Roles = []string{"admin"}
adminToken, _ := jwt.Sign(adminClaims, adminJWTSecret)
```

Copy `$TOKEN` from the `admin token: ...` line it logs at startup. Note `adminJWTSecret` must be at least 32 bytes — securetoken's HMAC-SHA256 ("auth" purpose) codec rejects shorter keys with `securetoken: invalid key`.

### (a) Health, readiness, and metrics

```bash
curl -s http://localhost:8080/
curl -s http://localhost:8080/_fh/health
curl -s http://localhost:8080/_fh/metrics
```

### (b) Enqueue a validated job

```bash
curl -s -X POST http://localhost:8080/jobs/email \
  -H "Content-Type: application/json" \
  -d '{"to":"a@b.com","subject":"hi","body":"hello"}'
```

Observed: `202 Accepted` with `{"job_id":"job_..."}`. An invalid body (missing/malformed `to`) gets `422` from `mw/validate` before the handler ever runs.

### (c) Admin-only route requires a valid, role-bearing JWT

```bash
curl -i http://localhost:8080/admin-only
curl -s http://localhost:8080/admin-only -H "Authorization: Bearer $TOKEN"
```

Observed: no token → `401` from `fh-contrib/mw/jwt`; with `$TOKEN` (containing `roles: ["admin"]`) → `200` with `{"ok":true,"scope":"admin"}` from `fh.RequireRole("admin")`.

### (d) Webhook signature verification

```bash
BODY='{"x":1}'
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "webhook-secret" | sed 's/^.* //')
curl -s -X POST http://localhost:8080/webhook \
  -H "Content-Type: application/json" \
  -H "X-Signature: sha256=$SIG" \
  -d "$BODY"
```

Observed: `200` with `{"accepted":true}`; an incorrect or missing `X-Signature` is rejected before the handler runs.

### (e) Operational endpoints

```bash
curl -s http://localhost:8080/_fh/admin/routes -H "X-Admin-Token: dev-admin"
curl -s http://localhost:8080/_fh/debug/pprof/ -H "X-Admin-Token: dev-admin"
```

## Adapting this

- Swap `jwt.Config{Key: ...}` for `PublicKey` + `Purpose: securetoken.PurposePublic` (Ed25519) to verify tokens issued by an external identity provider, or set `KeyFunc` for kid/footer-based key rotation via a `securetoken.KeyStore`.
- Replace the static `admin.StaticToken`/`pprof.StaticToken` auth with the same JWT + role check used on `/admin-only` to unify authentication across operational and application routes.
- Swap `pkg/storage/memory` for a durable `JournalStore`/`IdempotencyRepository`/`QueueStorage` backend (e.g. Postgres/Redis) before running this in front of real traffic — the in-memory store loses all queued jobs on restart.
- Tune `adaptiveconcurrency.Config.TargetLatency` and `bulkhead.Config.MaxConcurrent` against your actual dependency latency budget rather than the illustrative defaults here.

See [`fh-contrib/mw/jwt`](https://github.com/oarkflow/fh-contrib/tree/main/mw/jwt) and the `mw/*` packages under [`github.com/oarkflow/fh`](https://github.com/oarkflow/fh) for the full API of each middleware.
