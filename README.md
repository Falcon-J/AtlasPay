# AtlasPay

[![CI](https://github.com/Falcon-J/AtlasPay/actions/workflows/ci.yml/badge.svg)](https://github.com/Falcon-J/AtlasPay/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.25-00ADD8?logo=go)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

**A checkout system built to stay correct under concurrency, duplicate delivery, and crashes.**

AtlasPay is a Go checkout backend with four services: API gateway, Order/Saga, Payment, and Inventory. They coordinate through Kafka and PostgreSQL. It covers the questions that come up in a payments system design interview: *What happens if the same event arrives twice? What if two workers grab the same order? What if the process dies after charging the card but before confirming the order?* Each answer is enforced in code, covered by a test, and replayed in CI by a failure-injection script.

> Scope: AtlasPay is a reliability lab, not a production payment processor. The card network is simulated behind a `Gateway` interface. All numbers below come from local Docker Compose runs.

---

## Correctness guarantees

| Problem | Guarantee | How it is enforced | Proven by |
| --- | --- | --- | --- |
| Duplicate payment requests (retries, races) | At most one charge per idempotency key | `UNIQUE(idempotency_key)` + `INSERT ... ON CONFLICT DO NOTHING` as the concurrency boundary, never read-then-write | `TestConcurrentDuplicateRequestsCreateOnePayment` (64 goroutines), `scripts/payment-service-contract-smoke.ps1` |
| Replay of a declined or in-flight payment | A replay returns the **real** outcome; a declined payment can never confirm an order | Replay maps the stored status to its result; `processing` is resumed, not trusted | `TestReplayOfDeclinedPaymentStillFails`, `TestGatewayOutageLeavesPaymentResumable` |
| Two finalizers / two refunds racing | Exactly one state transition wins | Compare-and-set `UPDATE ... WHERE id = $1 AND status = $from` | `TestConcurrentRefundsSucceedOnce` (32 goroutines) |
| Overselling stock | Reserved quantity never exceeds stock | `SELECT ... FOR UPDATE` row lock + `CHECK (reserved_qty <= quantity)` | Schema constraint in `migrations/001_initial.sql`; load runs in `docs/evidence/` |
| Duplicate Kafka delivery of `order.created` | One saga per order, one reservation per `(order, sku)` | Lease-based `saga_claims` row + unique `(order_id, sku)` reservation index | `TestRepositoryClaimSagaLease`, `scripts/duplicate-event-smoke.ps1` |
| Order-service crash mid-saga | Saga resumes after restart and converges to exactly one reservation and one payment | Uncommitted Kafka offset is redelivered; lease expiry allows reclaim; every step is idempotent | `scripts/saga-crash-replay-smoke.ps1` (SIGKILL during payment) |
| Dependency outage (payment down, timeout) | **No compensation on unknown outcome.** Transient errors are retried with backoff; the saga is suspended, not rolled back | `saga.IsTransient` separates 5xx/timeouts from business declines (402/409) | `TestPersistentOutageSuspendsWithoutReleasingInventory` |
| Lost events between DB write and Kafka publish | Orders and their events commit atomically | Transactional outbox, leased publisher with retry | `scripts/outbox-recovery-smoke.ps1` (Kafka stopped during checkout) |
| Poison messages | Bounded retries, then dead-lettered without blocking the partition | 3 attempts with backoff, then `dead_letter_events` + `atlaspay.dlq` | `scripts/dlq-smoke.ps1` |
| Float rounding on money | Totals are exact | All amounts are `int64` minor units (cents) end to end; `BIGINT` columns with `CHECK` constraints | `TestCalculateTotalUsesExactMinorUnits` |
| Client tampering with prices | The client never sets a price | Order lines are priced from the inventory catalog on the server; unknown SKUs are rejected | `order.Service.CreateOrder` |

---

## Architecture

```mermaid
flowchart LR
    C[Client] --> G[API Gateway<br/>JWT auth, rate limit]
    G -->|private HTTP| O[Order/Saga service]
    G -->|private HTTP| I[Inventory service]
    G -->|private HTTP| P[Payment service]

    O -->|tx: order + outbox row| DB[(PostgreSQL)]
    O -->|outbox publisher| K[[Kafka: atlaspay.orders<br/>16 partitions]]
    K -->|16 consumer workers| O
    O -->|reserve / commit / release| I
    O -->|charge, idempotency key| P
    O -->|exhausted retries| DLQ[[atlaspay.dlq + dead_letter_events]]
    I --> DB
    P --> DB
    O -.cache-aside.-> R[(Redis)]
```

**Checkout saga:** `reserve_inventory → process_payment → commit_inventory → confirm_order`

- A **business failure** (card declined, out of stock) compensates in reverse order: the reservation is released and the order is marked `failed`.
- A **transient failure** (service down, 5xx, timeout) is retried in-process with capped exponential backoff. If it still fails, the saga is *suspended* and left `running`, so Kafka redelivery resumes it. Releasing stock while a payment's outcome is unknown could sell items a customer has already paid for. See [ADR 003](docs/adr/003-transient-vs-business-failures.md).

---

## Quick start

Requirements: Docker. Go 1.25 to run tests on the host. PowerShell 7 (`pwsh`) for the smoke suite.

```bash
make up          # Postgres, Redis, Kafka, topics, and the four services, then wait for health
make test        # unit tests
make test-race   # unit tests with the race detector
make smoke       # every failure-injection workflow that CI runs
make down        # stop and delete volumes
```

Try a checkout:

```bash
TOKEN=$(curl -s localhost:8080/api/auth/register -H 'Content-Type: application/json' \
  -d '{"email":"me@example.com","password":"correct-horse-9","first_name":"A","last_name":"B"}' | jq -r .data.access_token)

ORDER=$(curl -s localhost:8080/api/orders/ -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"items":[{"sku":"LAPTOP-001","quantity":1}]}' | jq -r .data.order.id)

curl -s localhost:8080/api/orders/$ORDER/saga -H "Authorization: Bearer $TOKEN" | jq '.data.status, .data.step_logs[].step_name'
```

Use SKU `FAIL-PAYMENT-001` to watch a declined payment compensate.

---

## Measured results (local Docker Compose)

| Scenario | Result | Evidence |
| --- | --- | --- |
| Sustained 1,000 RPM for 10 s, multi-SKU | 167/167 orders **completed**, completion p95 **520 ms** | [`completion-drain-load-output`](docs/evidence/completion-drain-load-output-2026-08-19.txt) |
| 12,500 RPM submit burst for 5 s | 1,042 accepted, 0% HTTP errors, submit p95 **162 ms** | [`order-submit-load-probe`](docs/evidence/order-submit-load-probe-2026-08-18.txt) |
| Same burst, drained to completion | 1,041/1,041 completed, completion p95 32 s (drain-bound) | [`checkout-load-probe-workers`](docs/evidence/checkout-load-probe-workers-2026-08-18.txt) |

The benchmark measures completion from PostgreSQL, not by polling the API, so the load generator does not distort the result. Burst numbers show back-pressure behavior, not sustained capacity. See [PERFORMANCE_RESULTS.md](docs/PERFORMANCE_RESULTS.md).

---

## API

| Method | Endpoint | Notes |
| --- | --- | --- |
| POST | `/api/auth/register`, `/api/auth/login`, `/api/auth/refresh`, `/api/auth/logout` | JWT access + refresh tokens |
| POST | `/api/orders/` | Starts checkout; prices come from the catalog |
| GET | `/api/orders/`, `/api/orders/{id}` | Owner only |
| GET | `/api/orders/{id}/saga` | Persisted saga state and step log; owner/admin |
| GET | `/api/payments/{id}` | Payment creation is internal only (public POST returns 405) |
| POST | `/api/payments/{id}/refund` | Admin only; exactly-once |
| GET | `/api/inventory/{sku}` | Amounts in `*_cents` |
| POST | `/api/inventory/restock` | Admin only |
| GET | `/health/live`, `/health/ready`, `/metrics` | Probes and Prometheus metrics |

Service-to-service calls use `/internal/v1/*` routes, protected by per-service tokens. Details: [SECURITY_PASS.md](docs/SECURITY_PASS.md).

---

## Repository layout

```text
cmd/                 four service entrypoints (api-gateway, order-, payment-, inventory-service)
internal/order       order domain, outbox, saga claims, Kafka handler
internal/payment     idempotent payments, gateway port, compare-and-set transitions
internal/inventory   row-locked reservations, commit/release
internal/common/saga orchestrator, transient-vs-business failure policy
internal/common/kafka consumer with bounded retry + DLQ
migrations/          ordered SQL, applied at startup under an advisory lock
scripts/             failure-injection smoke workflows, k6 load tests
docs/                ADRs, architecture notes, runbooks, recorded evidence
```

## Design notes

- [ADR 001: Kafka boundary](docs/adr/001-kafka-boundary.md)
- [ADR 002: DLQ publication state](docs/adr/002-dlq-publication-state.md)
- [ADR 003: Transient vs business failures, and money as integers](docs/adr/003-transient-vs-business-failures.md)
- [Architecture deep dive](docs/architecture/ARCHITECTURE_DEEP_DIVE.md) · [Runbooks](docs/runbooks/) · [Current state and limits](docs/CURRENT_STATE.md)

## Known limitations

- PostgreSQL is shared by the services, with separate tables for each owner. A real split would give each service its own database.
- The payment gateway is simulated. A real processor would be called with the same idempotency key.
- A suspended saga waits for Kafka redelivery or DLQ replay. There is no automatic sweeper for long outages yet.
- Kubernetes manifests are provided but have not been validated on a real cluster.

## License

[MIT](LICENSE)
