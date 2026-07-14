# Webhook Receiver

A webhook endpoint that is safe to expose on the public internet and safe to receive at-least-once, built from five middlewares stacked in order, each covering one failure mode:

| # | Middleware | Covers |
|---|---|---|
| 1 | `mw/recover` | A panic in the handler returns a 500 instead of killing the process |
| 2 | `mw/logger` | Every attempt — valid, forged, or duplicate — is logged |
| 3 | `mw/bodylimit` | Caps the payload before signature verification touches it |
| 4 | `mw/webhook` | Verifies the HMAC-SHA256 signature and timestamp, and rejects an identical (signature, timestamp) pair replayed within the tolerance window |
| 5 | `mw/requestdedup` | Deduplicates at the business layer by event ID, so a provider's *at-least-once* delivery retries (fresh signature, same event) don't get processed twice |

Layers 4 and 5 look similar but catch different things: `mw/webhook`'s replay store rejects a byte-for-byte resent request (an attacker replaying a captured request, or a naive retry that reuses the same signature); `mw/requestdedup` catches a legitimate provider retry that re-signs the same logical event with a new timestamp.

## Run

```bash
go run .
```

## Send a signed event

```bash
BODY='{"id":"evt_1","type":"payment.succeeded","data":{}}'
TS=$(date +%s)
SIG=$(printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "dev-webhook-secret" | sed 's/^.* //')

curl -i -X POST http://localhost:8080/webhooks/payments \
  -H "Content-Type: application/json" \
  -H "X-Signature: sha256=$SIG" \
  -H "X-Timestamp: $TS" \
  -d "$BODY"
```

First delivery returns `200` with `{"status":"processed",...}`.

- Resending the **exact same request** (same signature + timestamp) returns `401` — caught by `mw/webhook`'s replay store.
- Resending the **same event with a freshly signed request** (new `$TS`/`$SIG`, same `id` in the body) returns `200` with `{"status":"already_processed"}` — caught by `mw/requestdedup`, and reports success so the provider stops retrying.
- A request with a wrong or missing signature returns `401`.
- A body over 64 KiB returns `413` before signature verification runs.

## Adapting this

- Swap `Secret` for `SecretFunc` in the `webhook.Config` to look up a per-provider or per-tenant secret.
- Swap `requestdedup`'s in-memory store for a shared one (Redis, a database) in multi-instance deployments — both `mw/webhook`'s replay store and `mw/requestdedup`'s dedup store are process-local by default.
- For work that shouldn't run on the request goroutine, hand off to fh's durable queue (see [`mw/workflow`](../../mw/workflow) and [`examples/workflow`](../workflow)) instead of processing inline in the handler.

See [`mw/webhook/README.md`](../../mw/webhook/README.md) and [`mw/requestdedup/README.md`](../../mw/requestdedup/README.md).
