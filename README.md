# AtlasPay

[![CI](https://github.com/Falcon-J/AtlasPay/actions/workflows/ci.yml/badge.svg)](https://github.com/Falcon-J/AtlasPay/actions/workflows/ci.yml)

A checkout backend in Go that stays correct when requests time out, workers die and events arrive twice, with a simulator that tries to prove otherwise.

**[Try to break it in your browser](https://atlas-pay-two.vercel.app)**: remove a safeguard and the page finds the shortest sequence of events that charges a customer twice, oversells stock or loses an order. It runs this repository's Go code compiled to WebAssembly.

Four services (API gateway, Order/Saga, Payment, Inventory) coordinate through Kafka and PostgreSQL. It is a reliability project, not a payment processor: the card network is simulated, and every number below comes from a local machine.

## How it is tested

| | What runs | What it is good at |
| --- | --- | --- |
| `make sim` | The real order, payment, stock and saga code against modelled storage and network, through 100,000 seeded fault schedules | Rare timings. A failure is a seed that replays exactly. |
| PostgreSQL tests | Concurrent requests against a real database, plus one suite that checks the simulator's models against it | Locks, constraints and SQL |
| `make smoke` | The full stack in Docker with containers killed mid-checkout and Kafka stopped | Wiring between services |

The latest 100,000-schedule run injected 195,154 faults and found no violation. Removing any one of six safeguards makes some schedule fail, and a test checks that too. The simulator also found two bugs in AtlasPay that review had missed: [ADR 004](docs/adr/004-deterministic-simulation.md) describes them and what the simulator cannot see.

## What it guarantees

| Problem | What happens | How |
| --- | --- | --- |
| Customer presses Buy twice, or the reply is lost | One order | `Idempotency-Key` header, unique per user in PostgreSQL; a different basket under the same key gets 409 |
| Payment request is retried or races | At most one charge | One payment key per order, `INSERT ... ON CONFLICT DO NOTHING`, and the same key sent to the processor |
| Payment times out | Nothing is refunded or released until the outcome is known | Only an explicit 400, 402, 409 or 422 counts as a refusal ([ADR 003](docs/adr/003-transient-vs-business-failures.md)) |
| Something fails after the card was charged | The order moves forward, never back | Payment is the saga's pivot step |
| Two baskets want the same items | No overselling, no deadlock | Row locks taken in SKU order, plus a `CHECK` constraint |
| Kafka delivers an event twice, or two workers finish one order | Stock is deducted once | Leased saga claims; the reservation's status change decides who deducts |
| Customer cancels during checkout | Cancelled and never charged, or completed | Both compete for one compare-and-set on the order status |
| Worker dies mid-checkout | Another worker finishes the order | Every step is safe to repeat; a loop requeues work whose lease ran out |
| Kafka is down when the order is placed | The order is accepted and processed later | Transactional outbox |
| An event cannot be processed | Three attempts, then the dead-letter topic | `dead_letter_events` and `atlaspay.dlq` |

Money is `int64` cents throughout, and prices come from the catalog, never from the client.

## Architecture

```mermaid
flowchart LR
    C[Client] --> G[API gateway<br/>JWT, rate limit]
    G --> O[Order / Saga]
    G --> I[Inventory]
    G --> P[Payment]
    O -->|order + outbox row in one transaction| DB[(PostgreSQL)]
    O -->|outbox publisher| K[[Kafka: atlaspay.orders]]
    K -->|consumer workers| O
    O -->|reserve, commit, release| I
    O -->|charge| P
    O -->|after 3 attempts| DLQ[[atlaspay.dlq]]
    I --> DB
    P --> DB
```

Checkout is a saga: `reserve stock → charge card → deduct stock → confirm order`. A refusal before the charge releases the stock and marks the order `failed`. An outage pauses the order, which stays `processing` with its stock held until a worker can finish it.

## Run it

You need Docker. Go 1.25 runs the tests, and PowerShell 7 runs the smoke suite.

```bash
make up      # start PostgreSQL, Redis, Kafka and the four services
make test    # unit tests and 5,000 fault schedules
make sim     # 100,000 fault schedules, no Docker needed
make smoke   # kill real containers mid-checkout
make down    # stop and delete volumes
```

With the stack up, open [localhost:8080/console.html](http://localhost:8080/console.html), or use the API:

```bash
TOKEN=$(curl -s localhost:8080/api/auth/register -H 'Content-Type: application/json' \
  -d '{"email":"me@example.com","password":"correct-horse-9","first_name":"A","last_name":"B"}' | jq -r .data.access_token)

ORDER=$(curl -s localhost:8080/api/orders/ -H "Authorization: Bearer $TOKEN" \
  -H 'Idempotency-Key: my-first-order' -H 'Content-Type: application/json' \
  -d '{"items":[{"sku":"LAPTOP-001","quantity":1}]}' | jq -r .data.order.id)

curl -s localhost:8080/api/orders/$ORDER/saga -H "Authorization: Bearer $TOKEN" | jq '.data.status, .data.step_logs[].step_name'
```

SKU `FAIL-PAYMENT-001` shows a declined card.

## Measured locally, August 2026

| Load | Finished | Completion p95 |
| --- | --- | --- |
| 1,000 orders/min for 10 s | [167 of 167](docs/evidence/completion-drain-load-output-2026-08-19.txt) | 0.52 s |
| 12,500 orders/min for 5 s | [1,041 of 1,041](docs/evidence/checkout-load-probe-workers-2026-08-18.txt) | 32 s |

The second row is a queue draining after a burst, not capacity. Both runs predate the locking and recovery changes of December 2026 and have not been repeated since. [Method](docs/PERFORMANCE_RESULTS.md).

## API

| Method | Endpoint | Notes |
| --- | --- | --- |
| POST | `/api/auth/register`, `/api/auth/login`, `/api/auth/refresh`, `/api/auth/logout` | JWT access + refresh tokens |
| POST | `/api/orders/` | Starts checkout. Send an `Idempotency-Key` so a retry returns the same order |
| PATCH | `/api/orders/{id}/cancel` | Only before checkout starts; 409 after |
| GET | `/api/orders/`, `/api/orders/{id}` | Owner only |
| GET | `/api/orders/{id}/saga` | Persisted saga state and step log; owner/admin |
| GET | `/api/payments/{id}` | Payment creation is internal only (public POST returns 405) |
| POST | `/api/payments/{id}/refund` | Admin only; exactly-once |
| GET | `/api/inventory/{sku}` | Amounts in `*_cents` |
| POST | `/api/inventory/restock` | Admin only |
| GET | `/health/live`, `/health/ready`, `/metrics` | Probes and Prometheus metrics |

Service-to-service calls use `/internal/v1/*` routes, protected by per-service tokens. Details: [SECURITY_PASS.md](docs/SECURITY_PASS.md).

## Where to look

```text
internal/sim           fault simulator: scheduler, storage models, checks
internal/common/saga   saga steps, retries, refusal-or-outage decision
internal/order         orders, outbox, saga claims, recovery loop
internal/inventory     reservations and stock locks
internal/payment       idempotent payments, processor interface
internal/common/kafka  consumer with bounded retries and dead-letter topic
cmd/                   four services, and simlab (the WebAssembly build)
migrations/            SQL, applied at startup under an advisory lock
scripts/               smoke tests and load tests
```

Decisions: [Kafka boundary](docs/adr/001-kafka-boundary.md) · [dead-letter state](docs/adr/002-dlq-publication-state.md) · [refusals, outages and money](docs/adr/003-transient-vs-business-failures.md) · [fault simulation](docs/adr/004-deterministic-simulation.md). More: [architecture](docs/architecture.md), [runbooks](docs/runbooks/), [current state](docs/CURRENT_STATE.md).

## Limits

- The services share one PostgreSQL instance, each with its own tables. A real split would give each its own database.
- The card processor is simulated. A real one would receive the same idempotency key.
- An order can wait as long as an outage lasts, and nothing alerts on that yet.
- The Kubernetes manifests have not been run on a real cluster.

[MIT licensed](LICENSE)
