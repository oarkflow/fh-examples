// Command multi-tenant-api demonstrates a multi-tenant SaaS API built from
// seven middlewares stacked in order, each covering one concern:
//
//   - recover      panics in any handler return a 500 instead of killing the process
//   - requestid    every request gets a stable X-Request-ID for tracing/audit correlation
//   - logger       structured access log for every request, valid or not
//   - jwt          verifies the bearer token (fh-contrib's securetoken-backed
//     HMAC-SHA256 "auth" purpose) and populates fh.Principal
//   - tenant       resolves the tenant identity from the verified Principal's
//     tenant_id claim (falling back to the X-Tenant-ID header only when
//     there is no Principal yet), and stores it in Locals("tenant_id")
//   - tenantlimit  caps the number of concurrent in-flight requests per tenant,
//     so one noisy tenant can't starve another tenant's capacity
//   - audit        records a structured audit event for every mutating request,
//     tagged with the resolved tenant and the authenticated actor
//
// jwt runs before tenant so tenant can trust the verified tenant_id claim
// instead of a client-supplied header, which would otherwise let a caller
// spoof another tenant's ID.
package main

import (
	"log"
	"time"

	"github.com/oarkflow/fh"
	"github.com/oarkflow/fh-contrib/mw/jwt"
	"github.com/oarkflow/fh/mw/audit"
	"github.com/oarkflow/fh/mw/logger"
	"github.com/oarkflow/fh/mw/recover"
	"github.com/oarkflow/fh/mw/requestid"
	"github.com/oarkflow/fh/mw/tenant"
	"github.com/oarkflow/fh/mw/tenantlimit"
	"github.com/oarkflow/securetoken"
)

// jwtSecret would come from configuration/secret storage in a real
// deployment. It must be at least 32 bytes for jwt.Sign.
var jwtSecret = []byte("dev-multi-tenant-api-secret-key!")

func main() {
	// Token generation belongs to an identity provider in a real deployment;
	// it's done here only so the routes below are immediately curl-able.
	claimsA := securetoken.NewAccessClaims("alice", time.Hour)
	claimsA.TenantID = "tenant-a"
	tokenA, err := jwt.Sign(claimsA, jwtSecret)
	if err != nil {
		log.Fatal(err)
	}
	claimsB := securetoken.NewAccessClaims("bob", time.Hour)
	claimsB.TenantID = "tenant-b"
	tokenB, err := jwt.Sign(claimsB, jwtSecret)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("tenant-a token (alice): %s", tokenA)
	log.Printf("tenant-b token (bob):   %s", tokenB)

	app := fh.NewWithConfig(fh.Config{
		Audit: fh.AuditConfig{
			Enabled:  true,
			FilePath: ".fh-data/audit.jsonl",
		},
	})

	app.Use(recover.New())
	app.Use(requestid.New())
	app.Use(logger.New())

	api := app.Group("/api",
		jwt.New(jwt.Config{
			Key:     jwtSecret,
			Purpose: securetoken.PurposeAuth,
			// SetPrincipal defaults to true, populating fh.Principal from
			// the "sub" and "tenant_id" claims.
		}),
		fh.RequireAuth(),
		tenant.New(tenant.Config{
			Header:   "X-Tenant-ID",
			Required: true,
		}),
		// Concurrency-based isolation: at most 2 in-flight requests per
		// tenant at a time. A tenant that saturates its own limit gets a
		// 429; other tenants are unaffected because the counter is keyed
		// per tenant_id.
		tenantlimit.New(tenantlimit.Config{
			Limit:    2,
			LocalKey: "tenant_id",
		}),
	)

	api.Get("/projects", listProjects)

	api.Post("/projects",
		audit.New(audit.Config{
			Action:   "project.create",
			Resource: "project",
			ResourceID: func(c fh.Ctx) string {
				return c.Query("id", "new")
			},
		}),
		createProject,
	)

	api.Delete("/projects/:id",
		audit.New(audit.Config{
			Action:   "project.delete",
			Resource: "project",
			ResourceID: func(c fh.Ctx) string {
				return c.Param("id")
			},
		}),
		deleteProject,
	)

	log.Fatal(app.Listen(":18090"))
}

func listProjects(c fh.Ctx) error {
	// A short simulated delay stands in for real work (a DB query, a call to
	// a downstream service) so the per-tenant concurrency limit has a window
	// in which to actually bite when several requests for the same tenant
	// land at once.
	time.Sleep(300 * time.Millisecond)
	tenantID, _ := c.Locals("tenant_id").(string)
	return c.JSON(fh.Map{
		"tenant":   tenantID,
		"projects": []string{"demo-project"},
	})
}

func createProject(c fh.Ctx) error {
	tenantID, _ := c.Locals("tenant_id").(string)
	p, _ := fh.PrincipalFrom(c)
	return c.Status(fh.StatusCreated).JSON(fh.Map{
		"tenant": tenantID,
		"actor":  p.ID,
		"status": "created",
	})
}

func deleteProject(c fh.Ctx) error {
	tenantID, _ := c.Locals("tenant_id").(string)
	p, _ := fh.PrincipalFrom(c)
	return c.JSON(fh.Map{
		"tenant": tenantID,
		"actor":  p.ID,
		"status": "deleted",
		"id":     c.Param("id"),
	})
}
