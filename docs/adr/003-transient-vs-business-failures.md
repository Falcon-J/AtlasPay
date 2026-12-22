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

1. **Classify step errors.** Only an explicit business answer (400, 402, 409
   or 422 from the owning service) counts as a business failure. Everything
   else is transient: 5xx, deadlines, raw database errors, a cancelled
   context, a rejected service token. An error nobody anticipated must not
   refund or release anything. (The first version had this the other way
   round and treated unknown errors as business failures.)
2. **Retry transient failures, never compensate them.** The orchestrator
   retries the step with capped exponential backoff for a bounded budget
   (30 s by default). If the step still fails, the saga is *suspended*:
   it stays `running`, the order stays `processing`, the reservation is held,
   and `ErrSuspended` goes back to the Kafka consumer, so redelivery
   resumes the saga. Every step is idempotent, so a replay from the start
   is safe.
3. **Payment replays report the real outcome.** `completed` returns success,
   `failed` returns `402`, `refunded` returns `409`, and `processing` is
   resumed by charging again with the same idempotency key. Final status is
   written with a compare-and-set (`WHERE status = $from`), so concurrent
   replays and refunds cannot both win.
4. **Payment is the pivot.** Before a successful charge, a business failure
   compensates. After it, the saga only moves forward: a later failure
   suspends the saga instead of releasing stock the customer has paid for.
5. **A recovery loop owns abandoned work.** Every 15 seconds the order service
   looks for open sagas whose lease ran out, and for orders whose event was
   never claimed, and requeues their events.
6. **Money is `int64` minor units** end to end (`*_cents` JSON fields and
   `BIGINT` columns with `CHECK` constraints; migration 003). Order lines are
   priced from the inventory catalog on the server.

## Consequences

- A long outage keeps stock reserved until the payment outcome is known. That
  is the right trade for payments. The recovery loop keeps retrying, so stock
  is freed or sold once the payment service answers. There is no alert yet for
  an order that has been waiting unusually long.
- Resuming a `processing` payment requires the gateway to be idempotent on the
  key. Real processors such as Stripe and Adyen provide this. The simulated
  gateway is deterministic for saga keys.
- The JSON contract changed from `amount`/`total_price` to `amount_cents`/
  `total_cents`. Clients format the amounts for display.
