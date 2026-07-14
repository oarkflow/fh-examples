# Workflow Example

Demonstrates `mw/workflow` with a checkout flow that composes:

- **Sequential steps** — `validate`, `charge-payment`
- **Per-step timeout** — `validate` and `charge-payment` are bounded by a deadline context
- **Retry** — `charge-payment` retries up to twice with backoff on a flaky payment gateway
- **Parallel fan-out** — `reserve-inventory` and `send-confirmation` run concurrently
- **Compensation** — a failed inventory reservation is compensated instead of aborting checkout
- **Conditional branch** — picks standard vs. express shipping based on a header
- **Async job handoff** — shipment scheduling is handed off to the durable queue via `Job`
- **Observability hooks** — `OnStepStart` / `OnStepComplete` / `OnComplete` log each step

## Run

```bash
go run .
```

```bash
curl -i -X POST http://localhost:8080/orders \
  -H 'Content-Type: application/json' \
  -d '{"product_id":"p1","quantity":2}'

# Express shipping
curl -i -X POST http://localhost:8080/orders \
  -H 'Content-Type: application/json' \
  -H 'X-Shipping: express' \
  -d '{"product_id":"p1","quantity":2}'

# Validation failure (no retry/compensation involved)
curl -i -X POST http://localhost:8080/orders \
  -H 'Content-Type: application/json' \
  -d '{"product_id":"p1","quantity":0}'
```

A successful order returns `202 Accepted` with the assigned shipping method and the durable queue job ID for shipment scheduling. `charge-payment` and `reserve-inventory` are seeded with random failures so repeated requests exercise the retry and compensation paths.

See [`mw/workflow/README.md`](../../mw/workflow/README.md) and [`docs/middleware.md`](../../docs/middleware.md) for the full API.
