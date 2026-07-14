# Multi-Tenant API

A multi-tenant SaaS API where every tenant gets an isolated concurrency budget and every mutating request leaves an audit trail tied to the tenant and the authenticated actor. Built from seven middlewares stacked in order, each covering one concern:

| # | Middleware | Covers |
|---|---|---|
| 1 | `mw/recover` | A panic in any handler returns a 500 instead of killing the process |
| 2 | `mw/requestid` | Every request gets a stable `X-Request-ID`, used to correlate logs and audit events |
| 3 | `mw/logger` | Structured access log for every request, authenticated or not |
| 4 | `fh-contrib/mw/jwt` | Verifies the bearer token (securetoken's HMAC-SHA256 `auth` purpose) and populates `fh.Principal` (`sub` → actor ID, `tenant_id` → tenant claim) |
| 5 | `fh.RequireAuth()` | Rejects any request that reached this point without a Principal |
| 6 | `mw/tenant` | Resolves the tenant ID — from the verified Principal's `tenant_id` claim first, falling back to the `X-Tenant-ID` header only when there's no Principal yet — and stores it in `Locals("tenant_id")` |
| 7 | `mw/tenantlimit` | Caps concurrent in-flight requests *per tenant* (2 here) so one tenant saturating its own budget can't starve another tenant |
| — | `mw/audit` | Applied only to the mutating routes (`POST`/`DELETE /projects`); records a structured audit event with the resolved tenant and actor attached |

`jwt` runs before `tenant` deliberately: `tenant.New`'s extractor prefers the tenant ID from an already-verified `Principal` over the client-supplied `X-Tenant-ID` header, so a caller can't spoof another tenant by sending a different header value once authenticated. `mw/tenantlimit` here is **concurrency-based** (a live in-flight counter per tenant), not a token-bucket rate limiter — it caps how many requests for the same tenant can be in the handler at once, and releases the slot when the request finishes.

## Run

```bash
go run .
```

The server listens on `:18090`.

### Generate test JWTs

`main` signs two tokens on startup with `jwt.Sign` (fh-contrib) and prints them to the log — for illustration only, since a real deployment issues tokens from an identity provider, not the API process itself:

```go
claimsA := securetoken.NewAccessClaims("alice", time.Hour)
claimsA.TenantID = "tenant-a"
tokenA, _ := jwt.Sign(claimsA, jwtSecret)
```

Copy `$TOKEN_A`/`$TOKEN_B` from the `tenant-a token (alice): ...` / `tenant-b token (bob): ...` lines it logs at startup.

### (a) Valid JWT succeeds

```bash
curl -i http://localhost:18090/api/projects -H "Authorization: Bearer $TOKEN_A"
```

Observed: `200 OK` with `{"tenant":"tenant-a","projects":["demo-project"]}`.

### (b) Missing / invalid JWT is rejected

```bash
curl -i http://localhost:18090/api/projects
curl -i http://localhost:18090/api/projects -H "Authorization: Bearer garbage.token.here"
```

Observed: both return `401` (`fh-contrib/mw/jwt`'s error handler responds before `fh.RequireAuth()` is ever reached).

### (c) Per-tenant isolation

`GET /api/projects` sleeps 300ms to stand in for real work, so a burst of concurrent requests for the same tenant overlaps inside the 2-in-flight limit:

```bash
for i in $(seq 1 6); do
  curl -s -o /dev/null -w "A:%{http_code} " http://localhost:18090/api/projects -H "Authorization: Bearer $TOKEN_A" &
done
curl -s -o /dev/null -w "B:%{http_code} " http://localhost:18090/api/projects -H "Authorization: Bearer $TOKEN_B" &
wait
```

Observed: `A:429 A:429 A:429 A:429 A:200 A:200 B:200` — tenant A's 6 concurrent requests hit the limit (4 get `429`, only 2 run at a time), while tenant B's concurrent request still returns `200` because its counter is tracked separately by `tenant_id`.

### (d) Audit trail for mutating requests

```bash
curl -s -X POST "http://localhost:18090/api/projects?id=proj-2" -H "Authorization: Bearer $TOKEN_A"
curl -s -X DELETE http://localhost:18090/api/projects/proj-2 -H "Authorization: Bearer $TOKEN_A"
```

Observed: `201` then `200`, and `.fh-data/audit.jsonl` gains one line per mutating request:

```json
{"id":"aud_2588861b87fdff9fdcbc30215c164e97","time":"2026-07-14T12:07:15.689142141Z","tenant_id":"tenant-a","actor_id":"alice","actor_type":"user","action":"project.create","resource":"project","resource_id":"proj-2","result":"success","method":"POST","path":"/api/projects","ip":"::1","metadata":{"result":"success","status":201}}
{"id":"aud_b0fa49e5947bdf0c9c76d78873a0b7b3","time":"2026-07-14T12:07:15.703840475Z","tenant_id":"tenant-a","actor_id":"alice","actor_type":"user","action":"project.delete","resource":"project","resource_id":"proj-2","result":"success","method":"DELETE","path":"/api/projects/proj-2","ip":"::1","metadata":{"result":"success","status":200}}
```

`GET /api/projects` is not audited — only the routes wired with `audit.New(...)` are, keeping the audit ledger focused on state changes.

## Adapting this

- Swap `jwt.Config{Key: ...}` for `PublicKey` + `Purpose: securetoken.PurposePublic` (Ed25519) to verify tokens issued by an external identity provider instead of local HMAC signing, or set `KeyFunc` for kid/footer-based key rotation via a `securetoken.KeyStore`.
- Raise `tenantlimit.Config{Limit: ...}` per tenant plan/SLA by looking the limit up from a store inside a custom `Tenant` func instead of a single fixed value for all tenants.
- Point `fh.AuditConfig.Sink` at a durable/append-only sink (e.g. wrap `FileAuditSink` with `fh.NewHashChainAuditSink` for tamper-evidence) instead of the default local JSONL file for production compliance requirements.
- Add `tenant.Config{Validate: ...}` to check the resolved tenant against a known-tenant registry if requests can ever reach `mw/tenant` without a verified Principal (e.g. a public, unauthenticated route on the same tenant-scoped group).

See [`fh-contrib/mw/jwt`](https://github.com/oarkflow/fh-contrib/tree/main/mw/jwt), [`mw/tenant/README.md`](../../mw/tenant/README.md), [`mw/tenantlimit/README.md`](../../mw/tenantlimit/README.md), and [`mw/audit/README.md`](../../mw/audit/README.md) for the full API of each middleware.
