# Resilient Upstream

An edge route that calls a flaky, occasionally overloaded upstream reliably: one bad dependency can't take down the whole service, and under overload the server sheds load instead of queueing forever. Built from eight middlewares stacked in an order that matters:

| # | Middleware | Covers |
|---|---|---|
| 1 | `mw/recover` | A panic in the handler returns a 500 instead of killing the process |
| 2 | `mw/requestid` | Every request gets an ID for tracing across logs |
| 3 | `mw/logger` | Structured access log for every attempt |
| 4 | `mw/loadshed` | Server-wide admission control: rejects once too many requests are in flight across the whole process, before any resource is spent on them |
| 5 | `mw/bulkhead` | Route-level admission control: caps concurrent calls into *this* upstream at 3, so one slow dependency can't exhaust every server goroutine servicing other routes |
| 6 | `mw/timeout` | Bounds a single admitted attempt to 800ms via a deadline context, so a hung upstream can't hold a bulkhead slot forever |
| 7 | `mw/circuitbreaker` | Protects the upstream itself: opens after 3 consecutive failures (timeouts count as failures) and fails new calls immediately for 4s instead of letting them queue up on a dependency that's already down |
| 8 | `mw/proxy` | The actual reverse-proxied call to the upstream |

The ordering encodes three different questions, asked in sequence:

- **loadshed + bulkhead** — "should we even try?" Admission control runs first, before any work begins, so an overloaded server rejects cheaply instead of spending a goroutine, a bulkhead slot, and 800ms finding out the call was doomed anyway.
- **timeout** — "how long do we try for?" It sets the deadline context that both the circuit breaker's bookkeeping and the proxy's outbound HTTP client observe, bounding one attempt regardless of what the upstream is doing.
- **circuitbreaker** — "is trying still a good idea?" It sits closest to the upstream, once a call is already admitted and time-boxed, and stops sending new calls to a dependency that keeps failing.

The example includes a self-contained fake "orders" upstream (`runUpstream`, plain `net/http`, port `18093`) that can be made slow or made to fail via a `mode` query parameter, so the whole stack has something real to react to.

## Run

```bash
go run .
```

The edge app listens on `:18092`; the fake upstream listens on `127.0.0.1:18093` and is not exposed directly.

### 1. Normal request succeeds

```bash
curl -s -w '\nHTTP:%{http_code} time:%{time_total}s\n' http://localhost:18092/orders
```

```
{"order_id":"ord_1","status":"accepted"}
HTTP:200 time:0.002703s
```

### 2. A slow upstream is cut off by the timeout

The upstream sleeps 3s for `mode=slow`, but the edge's `timeout.New(800 * time.Millisecond)` bounds the whole attempt:

```bash
curl -s -w '\nHTTP:%{http_code} time:%{time_total}s\n' "http://localhost:18092/orders?mode=slow"
```

```
HTTP:502 time:0.801423s
```

Observed latency is ~800ms, not 3s — the deadline context installed by `mw/timeout` is what aborts the outbound call. The status surfaces as `502` rather than `mw/timeout`'s own branded response: `mw/proxy` wraps `httputil.ReverseProxy`, whose default `ErrorHandler` writes `502` to the response directly as soon as the outbound request fails, before control returns to the timeout middleware wrapping it. The cutoff still happened exactly where it should; only the status code shown to the caller comes from the proxy layer instead of the timeout layer. A production `ErrorHandler` on `proxy.Config` can customize this if a specific status/body is required.

### 3. The circuit breaker opens after repeated upstream failures

Three consecutive failures (`FailureThreshold: 3`) open the breaker; timeouts count as failures too, so either `mode=fail` or `mode=slow` repeated three times will trip it. This trace uses explicit failures for a deterministic demo:

```bash
for i in 1 2 3; do curl -s -o /dev/null -w "fail$i HTTP:%{http_code}\n" "http://localhost:18092/orders?mode=fail"; done
curl -s -w '\nHTTP:%{http_code} time:%{time_total}s\n' "http://localhost:18092/orders"
```

```
fail1 HTTP:500
fail2 HTTP:500
fail3 HTTP:500
{"retry_after_ms":3987,"consec_failures":0,"error":"circuit_open","state":"open"}
HTTP:503 time:0.000839s
```

The 4th request — a plain `mode`-less request that the upstream would happily accept — is rejected in under a millisecond without ever reaching the upstream: the breaker is open, so it fails fast instead of piling another caller onto a dependency that's already down.

After `ResetAfter` (4s) elapses, the breaker admits one probe; if it succeeds, the breaker closes again:

```bash
sleep 4.5
curl -s -w '\nHTTP:%{http_code} time:%{time_total}s\n' "http://localhost:18092/orders"
```

```
{"order_id":"ord_1","status":"accepted"}
HTTP:200 time:0.001892s
```

### 4. The bulkhead sheds excess concurrent load rather than queueing it

`bulkhead.New` is configured with `MaxConcurrent: 3` and `Timeout: 0` (reject immediately, don't wait for a slot). Firing 10 concurrent requests at the slow upstream:

```bash
for i in $(seq 1 10); do
  ( curl -s -o /dev/null -w "req$i HTTP:%{http_code} time:%{time_total}s\n" "http://localhost:18092/orders?mode=slow" ) &
done
wait
```

```
req5 HTTP:503 time:0.000965s
req4 HTTP:503 time:0.000782s
req9 HTTP:503 time:0.000487s
req6 HTTP:503 time:0.000681s
req8 HTTP:503 time:0.000563s
req10 HTTP:503 time:0.000594s
req7 HTTP:503 time:0.000714s
req2 HTTP:502 time:0.801208s
req1 HTTP:502 time:0.801892s
req3 HTTP:502 time:0.801237s
```

3 requests are admitted and run to the 800ms timeout; the other 7 are rejected by the bulkhead in under a millisecond (`503 bulkhead_limit_exceeded`) instead of queueing behind the 3 in-flight slots. Note that the 3 admitted requests are also 3 consecutive failures from the circuit breaker's point of view — a burst like this can trip the breaker as a side effect, which is the correct interaction: sustained overload on a slow dependency should end with the breaker protecting it, not just the bulkhead.

## Adapting this

- The `800ms` / `3` failures / `4s` reset / `3` concurrent are picked to make the demo fast and deterministic; size them from real upstream latency percentiles and traffic volume instead.
- `loadshed`'s thresholds here (`MaxInFlight: 50`) are a generous, server-wide backstop — the primary control for a specific route should usually be its own `bulkhead`. Add `MaxGoroutines` / `MaxHeapAlloc` to `loadshed.Config` for goroutine- or memory-pressure-based shedding in production.
- Give `proxy.Config.ErrorHandler` a custom implementation if callers need a specific status/body for upstream failures — the default `httputil.ReverseProxy` behavior (as seen in the timeout demo above) writes its own `502` before other middleware gets a chance to shape the response.
- `circuitbreaker.New` returns a `*Breaker`; keep a reference to it (as this example does) to expose `.Snapshot()` on a metrics/health endpoint, the way [`examples/api-gateway`](../api-gateway) exposes `mw/metrics`.
- For a route that fans out to multiple upstreams, give each its own `bulkhead` and `circuitbreaker` instance — sharing one instance across upstreams means one dependency's failures throttle a healthy one.

See [`mw/timeout/README.md`](../../mw/timeout/README.md), [`mw/bulkhead/README.md`](../../mw/bulkhead/README.md), [`mw/circuitbreaker/README.md`](../../mw/circuitbreaker/README.md), [`mw/loadshed/README.md`](../../mw/loadshed/README.md), and [`mw/proxy/README.md`](../../mw/proxy/README.md) for the full API of each. See [`examples/api-gateway`](../api-gateway) for a complementary edge stack (auth, rate limiting, CORS) in front of a proxied upstream.
