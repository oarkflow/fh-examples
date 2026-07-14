# API Gateway

A public-facing edge that fronts an internal service, built from the production middleware baseline in [`docs/middleware.md`](../../docs/middleware.md), wired to a real reverse-proxied upstream. Each middleware owns exactly one edge concern so the upstream never has to implement auth, rate limiting, or fault isolation itself.

| Order | Middleware | Concern |
|---|---|---|
| 1 | `mw/recover` | A panic anywhere downstream returns 500 instead of dropping the connection |
| 2 | `mw/requestid` | Every request gets a correlatable ID |
| 3 | `mw/logger` | Structured access log |
| 4 | `mw/security` | Hardened response headers (`X-Content-Type-Options`, `X-Frame-Options`, HSTS, ...) |
| 5 | `mw/cors` | Browser cross-origin policy for the allowed frontend origin |
| 6 | `mw/metrics` | RED metrics (`/​_gateway/metrics`, `/​_gateway/metrics/prometheus`) |
| 7 | `mw/ratelimiter` | Per-key request budget (route-scoped, before auth) |
| 8 | `mw/apikey` | Authenticates the caller |
| 9 | `mw/circuitbreaker` | Opens after repeated upstream failures so callers fail fast instead of piling up on a dead dependency |
| 10 | `mw/proxy` | Reverse-proxies the authenticated, rate-limited, breaker-protected request to the upstream |

Rate limiting runs before auth so an unauthenticated flood is bounded too; the circuit breaker wraps only the proxy call so it reacts to upstream health, not to 401s from bad API keys.

## Run

```bash
go run .
```

This also starts a tiny in-process stand-in backend on `127.0.0.1:19091` (via `net/http`, unrelated to fh) with `/users` and `/users/fail` routes, so the example is self-contained.

```bash
# No API key -> 401, never reaches the upstream
curl -i http://localhost:8080/api/users/users

# Valid key -> 200, proxied response from the upstream
curl -i -H "X-API-Key: demo-key" http://localhost:8080/api/users/users

# Security headers are present on every response
curl -sD - -o /dev/null -H "X-API-Key: demo-key" http://localhost:8080/api/users/users | grep -i "x-frame\|x-content-type\|strict-transport"

# Live metrics
curl -s http://localhost:8080/_gateway/metrics

# Live circuit breaker state
curl -s http://localhost:8080/_gateway/breaker
```

### Circuit breaker

The breaker's consecutive-failure counter lives for the life of the process and is shared by every request to `/api/users/*path` — successes reset it, failures increment it. **Run this against a freshly started server** (or check `/_gateway/breaker` first): if you've already sent requests to this route earlier in the same run, the count won't start at zero and 3 more failures may not be what tips it open.

```bash
# Check current state before starting
curl -s http://localhost:8080/_gateway/breaker
# {"state":"closed","consecutive_failures":0,"accepted":0,"rejected":0}

# Trip the breaker: 3 consecutive failures against the failing upstream route
for i in 1 2 3; do curl -s -o /dev/null -w "%{http_code} " -H "X-API-Key: demo-key" http://localhost:8080/api/users/users/fail; done
# 500 500 500

curl -s http://localhost:8080/_gateway/breaker
# {"state":"open","consecutive_failures":0,"accepted":3,"rejected":0}
# consecutive_failures reads 0 here because the counter is reset once the
# breaker opens; "state":"open" is what to check.

# The next call fails fast with 503 instead of waiting on the dead upstream
curl -i -H "X-API-Key: demo-key" http://localhost:8080/api/users/users/fail
# {"error":"upstream_unavailable","state":"open"}
```

After `ResetAfter` (5s), the breaker admits one probe; a successful probe closes it again.

## Adapting this

- Swap `apikey.Config{Keys: [...]}` for `apikey.Config{Store: ...}` to support revocation and scopes, or swap the whole layer for `mw/jwt` if callers authenticate with tokens instead of static keys.
- Swap `ratelimiter.Config{}`'s default in-memory store for a shared store in multi-instance deployments.
- Add `mw/bulkhead` and `mw/loadshed` in front of the proxy call if the upstream is also capacity-constrained — see [`examples/resilient-upstream`](../resilient-upstream) for that combination.
- For routing to more than one backend, replace the single `proxy.New` call with `proxy.Gateway(map[string]proxy.Config{...})` (see [Native Features](../../docs/native-features.md#gateway--reverse-proxy)).

See [`docs/middleware.md`](../../docs/middleware.md) for the full recommended production ordering.
