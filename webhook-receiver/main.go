// Command webhook-receiver shows a production-shaped webhook ingestion
// endpoint built from five middlewares, each covering one failure mode:
//
//   - recover        panics in the handler never take the process down
//   - bodylimit      caps payload size before anything else touches the body
//   - webhook        verifies the HMAC signature and rejects replayed signatures
//   - requestdedup   deduplicates at the business layer by event ID, so a
//     provider's at-least-once delivery retries don't double-process an event
//   - logger         structured access log for every attempt, valid or not
package main

import (
	"encoding/json"
	"log"
	"time"

	"github.com/oarkflow/fh"
	"github.com/oarkflow/fh/mw/bodylimit"
	"github.com/oarkflow/fh/mw/logger"
	"github.com/oarkflow/fh/mw/recover"
	"github.com/oarkflow/fh/mw/requestdedup"
	"github.com/oarkflow/fh/mw/webhook"
)

// webhookSecret would come from configuration/secret storage per provider in
// a real deployment.
var webhookSecret = []byte("dev-webhook-secret")

type webhookEvent struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

func main() {
	app := fh.New()

	app.Use(recover.New())
	app.Use(logger.New())

	dedup := requestdedup.NewMiddleware(requestdedup.Config{
		// Dedupe on the event ID inside the payload, not method+path+body,
		// so retried deliveries with re-serialized-but-equivalent JSON still
		// collapse to a single processed event.
		Window: 10 * time.Minute,
		KeyFunc: func(c fh.Ctx) string {
			var evt webhookEvent
			if err := json.Unmarshal(c.Body(), &evt); err != nil || evt.ID == "" {
				return ""
			}
			return "webhook:" + evt.ID
		},
		OnDuplicate: func(c fh.Ctx, e *requestdedup.Entry) error {
			// Webhook providers expect 200 for events they've already
			// delivered; a 409/5xx here just triggers more retries.
			return c.Status(fh.StatusOK).JSON(fh.Map{"status": "already_processed"})
		},
	})

	app.Post("/webhooks/payments",
		bodylimit.New(64<<10), // 64 KiB is generous for a payment event
		webhook.New(webhook.Config{
			Secret:           webhookSecret,
			Header:           "X-Signature",
			TimestampHeader:  "X-Timestamp",
			Tolerance:        5 * time.Minute,
			RequireTimestamp: true,
		}),
		dedup,
		handlePaymentWebhook,
	)

	log.Fatal(app.Listen(":8080"))
}

func handlePaymentWebhook(c fh.Ctx) error {
	var evt webhookEvent
	if err := c.BodyParser(&evt); err != nil {
		return fh.NewHTTPError(fh.StatusBadRequest, "INVALID_PAYLOAD", "invalid webhook payload")
	}
	log.Printf("processing payment event %s (%s)", evt.ID, evt.Type)
	return c.JSON(fh.Map{"status": "processed", "event_id": evt.ID})
}
