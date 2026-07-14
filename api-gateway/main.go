// Command api-gateway shows a public-facing API gateway edge built from the
// production middleware baseline documented in docs/middleware.md, wired to
// a real reverse-proxied upstream:
//
//	recover        -> requestid -> logger -> security -> cors ->
//	ratelimiter -> apikey -> circuitbreaker -> proxy
//
// Each middleware handles exactly one edge concern so the upstream service
// never has to implement auth, rate limiting, or fault isolation itself.
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"time"

	"github.com/oarkflow/fh"
	"github.com/oarkflow/fh/mw/apikey"
	"github.com/oarkflow/fh/mw/circuitbreaker"
	"github.com/oarkflow/fh/mw/cors"
	"github.com/oarkflow/fh/mw/logger"
	"github.com/oarkflow/fh/mw/metrics"
	"github.com/oarkflow/fh/mw/proxy"
	"github.com/oarkflow/fh/mw/ratelimiter"
	"github.com/oarkflow/fh/mw/recover"
	"github.com/oarkflow/fh/mw/requestid"
	"github.com/oarkflow/fh/mw/security"
)

func main() {
	go runUpstream() // fake "users" backend at :9000, stand-in for a real service

	app := fh.New()

	app.Use(recover.New())
	app.Use(requestid.New())
	app.Use(logger.New())
	app.Use(security.New())
	app.Use(cors.New(cors.Config{
		AllowOrigins: []string{"https://app.example.com"},
		AllowMethods: []string{"GET", "POST"},
	}))

	m := metrics.New()
	app.Use(m.Middleware())
	app.Get("/_gateway/metrics", m.Handler())
	app.Get("/_gateway/metrics/prometheus", func(c fh.Ctx) error {
		return c.SendString(m.Prometheus())
	})

	breaker := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 3,
		ResetAfter:       5 * time.Second,
		OnReject: func(c fh.Ctx, snap circuitbreaker.Snapshot) error {
			return c.Status(fh.StatusServiceUnavailable).JSON(fh.Map{
				"error": "upstream_unavailable",
				"state": snap.State.String(),
			})
		},
	})

	// The breaker's consecutive-failure counter lives for the life of the
	// process and is shared by every request to /api/users/*path, success
	// or failure. Expose it so its current state is observable instead of
	// inferred from response codes — useful when testing interactively,
	// since earlier requests in the same run (including successes, which
	// reset the counter) shift what a fresh burst of failures will do.
	app.Get("/_gateway/breaker", func(c fh.Ctx) error {
		snap := breaker.Snapshot()
		return c.JSON(fh.Map{
			"state":                snap.State.String(),
			"consecutive_failures": snap.ConsecutiveFailures,
			"accepted":             snap.Accepted,
			"rejected":             snap.Rejected,
		})
	})

	upstream := proxy.New(proxy.Config{
		Target:      "http://127.0.0.1:19091",
		StripPrefix: "/api/users",
		Timeout:     2 * time.Second,
	})

	// Per-route edge policy: rate limit, then API key auth, then circuit
	// breaker in front of the reverse proxy. Auth failures never count
	// against the rate limit budget of a caller with no valid key; the
	// breaker only opens on upstream failures, not on 401s.
	app.All("/api/users/*path",
		ratelimiter.New(ratelimiter.Config{Max: 20, Window: time.Minute}),
		apikey.New(apikey.Config{Header: "X-API-Key", Keys: []string{"demo-key"}}),
		breaker.Handler(),
		upstream,
	)

	log.Fatal(app.Listen(":8080"))
}

// runUpstream is a minimal stand-in for a real backend service so this
// example is self-contained. It has nothing to do with fh.
func runUpstream() {
	mux := http.NewServeMux()
	mux.HandleFunc("/users", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"users": []map[string]any{{"id": 1, "name": "Ada"}, {"id": 2, "name": "Grace"}},
		})
	})
	mux.HandleFunc("/users/fail", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:19091", mux))
}
