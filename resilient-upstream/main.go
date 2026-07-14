// Command resilient-upstream shows an edge route that calls a flaky,
// occasionally overloaded upstream reliably: capacity is protected before
// any work begins, each attempt is time-boxed, and a repeatedly failing
// upstream is fenced off instead of being hammered by every new request.
//
// Middleware order and why it is this order, not another:
//
//	recover -> requestid -> logger ->
//	loadshed -> bulkhead -> timeout -> circuitbreaker -> proxy
//
//   - loadshed        admission control for the whole server: reject before
//     the request consumes any resource at all when the process is already
//     over capacity (in-flight count here; goroutines/heap in production).
//   - bulkhead        admission control for *this route*: caps concurrent
//     calls into the upstream so one slow dependency can't exhaust every
//     server goroutine servicing other routes. Runs after loadshed because
//     it is a narrower, route-scoped limit — no point checking it if the
//     server-wide gate already rejected the request.
//   - timeout         bounds a single admitted attempt. It sets a deadline
//     context that both the circuit breaker's bookkeeping and the proxy's
//     outbound HTTP client observe, so a hung upstream can't hold a
//     bulkhead slot forever.
//   - circuitbreaker  protects the upstream itself, once a call is already
//     admitted and time-boxed: after repeated failures it opens and fails
//     new calls immediately, instead of letting them queue up on a
//     dependency that's already down.
//   - proxy           the actual reverse-proxied call to the upstream.
//
// loadshed and bulkhead answer "should we even try?"; timeout answers "how
// long do we try for?"; circuitbreaker answers "is trying still a good
// idea?".
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/oarkflow/fh"
	"github.com/oarkflow/fh/mw/bulkhead"
	"github.com/oarkflow/fh/mw/circuitbreaker"
	"github.com/oarkflow/fh/mw/loadshed"
	"github.com/oarkflow/fh/mw/logger"
	"github.com/oarkflow/fh/mw/proxy"
	"github.com/oarkflow/fh/mw/recover"
	"github.com/oarkflow/fh/mw/requestid"
	"github.com/oarkflow/fh/mw/timeout"
)

func main() {
	go runUpstream() // fake "orders" backend at :18093, stand-in for a real service

	app := fh.New()

	app.Use(recover.New())
	app.Use(requestid.New())
	app.Use(logger.New())

	// Server-wide admission control: sheds load once too many requests are
	// in flight across the whole process, regardless of which route they
	// hit. Generous relative to the route-level bulkhead below — this is a
	// last-resort backstop, not the primary control for this route.
	shed := loadshed.New(loadshed.Config{
		MaxInFlight: 50,
		RetryAfter:  time.Second,
	})

	// Route-level admission control: at most 3 concurrent calls into the
	// orders upstream. Timeout: 0 means "reject immediately" rather than
	// queue waiting for a slot — under overload we want callers to fail
	// fast, not pile up waiting behind a bulkhead too.
	bh := bulkhead.New(bulkhead.Config{
		MaxConcurrent: 3,
		Timeout:       0,
	})

	// Bounds a single admitted attempt at 800ms. The deadline context this
	// installs is what both the circuit breaker's timing and the proxy's
	// outbound request observe.
	bound := timeout.New(800 * time.Millisecond)

	// Opens after 3 consecutive failures and stays open for 4s before
	// probing again, so a dead upstream stops receiving new calls instead
	// of every request timing out against it individually.
	breaker := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 3,
		ResetAfter:       4 * time.Second,
		OnReject: func(c fh.Ctx, snap circuitbreaker.Snapshot) error {
			return c.Status(fh.StatusServiceUnavailable).JSON(fh.Map{
				"error":           "circuit_open",
				"state":           snap.State.String(),
				"retry_after_ms":  snap.RetryAfter.Milliseconds(),
				"consec_failures": snap.ConsecutiveFailures,
			})
		},
	})

	// The proxy's own dial/handshake/header timeout is a generous safety
	// net, not the primary bound — deliberately looser than the 800ms
	// timeout middleware above it, so it's mw/timeout's deadline context
	// (propagated via c.Context()) that actually cuts off a slow upstream,
	// and the caller sees the branded timeout response instead of a raw
	// transport error.
	upstream := proxy.New(proxy.Config{
		Target:  "http://127.0.0.1:18093",
		Timeout: 5 * time.Second,
	})

	app.All("/orders", shed, bh, bound, breaker.Handler(), upstream)

	log.Fatal(app.Listen(":18092"))
}

// runUpstream is a minimal stand-in for a real backend service so this
// example is self-contained. It has nothing to do with fh. It can be made
// slow or made to fail via a query parameter so the middleware stack above
// has something real to react to.
func runUpstream() {
	mux := http.NewServeMux()
	mux.HandleFunc("/orders", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("mode") {
		case "slow":
			// Slower than the edge's 800ms timeout, and slower than the
			// bulkhead's callers care to wait.
			time.Sleep(3 * time.Second)
			writeJSON(w, http.StatusOK, map[string]any{"status": "accepted", "delayed": true})
		case "fail":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			writeJSON(w, http.StatusOK, map[string]any{"status": "accepted", "order_id": "ord_1"})
		}
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:18093", mux))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
