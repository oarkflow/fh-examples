// Command workflow demonstrates mw/workflow: sequential steps, conditional
// branching, parallel fan-out, retry, per-step timeout, compensation on
// failure, observability hooks, and handing work off to the durable queue.
package main

import (
	"errors"
	"log"
	"math/rand"
	"time"

	"github.com/oarkflow/fh"
	"github.com/oarkflow/fh/mw/workflow"
)

func main() {
	app := fh.NewWithConfig(fh.Config{
		Reliability: fh.ReliabilityConfig{
			Enabled:      true,
			DataDir:      ".fh-data",
			QueueEnabled: true,
			QueueWorkers: 2,
		},
	})

	app.Post("/orders", checkoutWorkflow().Handler())

	log.Fatal(app.Listen(":8080"))
}

// checkoutWorkflow validates a request, charges payment with retry, then
// fans out inventory reservation and email notification in parallel, and
// finally hands off shipment scheduling to the durable job queue.
func checkoutWorkflow() *workflow.Workflow {
	shipping := workflow.New("ship-standard").
		Condition(func(c fh.Ctx) bool { return c.Get("X-Shipping") != "express" }).
		Use("schedule-standard", func(c fh.Ctx) error {
			c.Locals("shipping", "standard")
			return nil
		})

	express := workflow.New("ship-express").
		Condition(func(c fh.Ctx) bool { return c.Get("X-Shipping") == "express" }).
		Use("schedule-express", func(c fh.Ctx) error {
			c.Locals("shipping", "express")
			return nil
		})

	reserveInventory := workflow.New("reserve-inventory").
		Use("reserve", func(c fh.Ctx) error {
			// Simulate a flaky downstream inventory service.
			if rand.Intn(4) == 0 {
				return errors.New("inventory service timeout")
			}
			return nil
		})

	sendConfirmation := workflow.New("send-confirmation").
		Use("email", func(c fh.Ctx) error {
			log.Printf("confirmation email queued for %s", c.Locals("request_id"))
			return nil
		})

	return workflow.New("checkout").
		OnStepStart(func(step string) {
			log.Printf("[checkout] starting step %q", step)
		}).
		OnStepComplete(func(step string, err error, dur time.Duration) {
			log.Printf("[checkout] step %q finished in %s err=%v", step, dur, err)
		}).
		OnComplete(func(err error, dur time.Duration) {
			log.Printf("[checkout] workflow finished in %s err=%v", dur, err)
		}).
		OnError(func(step string, err error) error {
			// Compensate for a failed inventory reservation instead of
			// aborting the whole checkout: release any partial hold and
			// let the caller retry payment capture out of band.
			if step == "fan-out" {
				log.Printf("[checkout] compensating after %q: %v", step, err)
				return nil
			}
			return err
		}).
		UseWithOptions("validate", func(c fh.Ctx) error {
			var req struct {
				ProductID string `json:"product_id"`
				Quantity  int    `json:"quantity"`
			}
			if err := c.BodyParser(&req); err != nil {
				return fh.NewHTTPError(fh.StatusBadRequest, "INVALID_BODY", "invalid order payload")
			}
			if req.Quantity <= 0 {
				return fh.NewHTTPError(fh.StatusUnprocessableEntity, "INVALID_QUANTITY", "quantity must be positive")
			}
			return nil
		}, workflow.WithTimeout(2*time.Second)).
		UseWithOptions("charge-payment", func(c fh.Ctx) error {
			// Simulate an occasionally slow/flaky payment gateway; retried
			// up to twice with a short backoff before giving up.
			if rand.Intn(3) == 0 {
				return errors.New("payment gateway busy")
			}
			return nil
		}, workflow.WithRetry(2, 50*time.Millisecond), workflow.WithTimeout(3*time.Second)).
		Parallel("fan-out", reserveInventory, sendConfirmation).
		Branch("shipping", express, shipping).
		Job("schedule-shipment", "shipment.schedule").
		Use("respond", func(c fh.Ctx) error {
			return c.Status(fh.StatusAccepted).JSON(fh.Map{
				"status":   "accepted",
				"shipping": c.Locals("shipping"),
				"job_id":   c.Locals("job_id"),
			})
		})
}
