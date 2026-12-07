# ADR 003: Transient vs business failures, and money as integers

Date: 2026-12-07
Status: accepted

## Context

The checkout saga used to compensate on any step error. If the payment
service was down or timed out, the saga released the inventory reservation and
failed the order. But a timeout does not mean the charge failed: the
processor may have approved it. Compensating on an unknown outcome can leave a
customer charged for an order that was cancelled.

Separately, a replayed payment request returned the stored payment with no
error even when that payment was `failed` or still `processing`. A redelivered
saga could therefore confirm an order whose payment was declined.

Amounts were `float64` in Go, and order prices were hardcoded.

## Decision

1. **Classify step errors.** `saga.IsTransient` treats 5xx and deadline errors
   as infrastructure failures and everything else (402 declined, 400
   insufficient stock, 409 conflict) as business failures.
2. **Retry transient failures, never compensate them.** The orchestrator
   retries the step with capped exponential backoff for a bounded budget
   (30 s by default). If the step still fails, the saga is *suspended*:
   it stays `running`, the order stays `pending`, the reservation is held,
   and `ErrSuspended` goes back to the Kafka consumer, so redelivery
   resumes the saga. Every step is idempotent, so a replay from the start
   is safe.
3. **Payment replays report the real outcome.** `completed` returns success,
   `failed` returns `402`, `refunded` returns `409`, and `processing` is
   resumed by charging again with the same idempotency key. Final status is
   written with a compare-and-set (`WHERE status = $from`), so concurrent
   replays and refunds cannot both win.
4. **Money is `int64` minor units** end to end (`*_cents` JSON fields and
   `BIGINT` columns with `CHECK` constraints; migration 003). Order lines are
   priced from the inventory catalog on the server.

## Consequences

- A long outage keeps stock reserved until the payment outcome is known. That
  is the right trade for payments, but it needs an operator path. Today that
  path is Kafka redelivery followed by DLQ replay. A reservation-expiry
  sweeper that first asks the processor for the payment's status is the
  natural next step.
- Resuming a `processing` payment requires the gateway to be idempotent on the
  key. Real processors such as Stripe and Adyen provide this. The simulated
  gateway is deterministic for saga keys.
- The JSON contract changed from `amount`/`total_price` to `amount_cents`/
  `total_cents`. Clients format the amounts for display.
