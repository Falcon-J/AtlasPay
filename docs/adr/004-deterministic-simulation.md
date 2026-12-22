# ADR 004: Test checkout with a deterministic fault simulator

Date: 2026-12-22
Status: accepted

## Context

The bugs that matter in this system depend on timing: two workers holding the
same order, a reply lost after the card was charged, a worker that dies between
two writes. The Compose smoke tests kill real containers, but each run covers a
handful of timings, takes minutes, and is hard to repeat when it fails.

Reading the code against real PostgreSQL turned up several such bugs that the
existing tests had missed, including reservations that deadlocked on opposite
line orders and stock that could be deducted twice.

## Decision

Run the real order, payment, inventory and saga packages against small models
of PostgreSQL, Kafka, the network and the card processor, all inside one
process (`internal/sim`).

- **One scheduler, one seed.** Every store call, network call, timer and message
  delivery yields to a scheduler that picks what runs next from a seeded random
  source. Time is virtual. The same seed gives the same trace.
- **Injected faults.** Lost requests, lost replies, database errors, duplicate
  deliveries, consumer rebalances, workers killed mid-step, shoppers who retry
  or cancel.
- **Checked after every schedule.** Nobody is charged twice for one purchase.
  A failed or cancelled order holds no money. A confirmed order was paid for.
  Stock adds up and is never oversold. Every order reaches a final state once
  the faults stop.
- **Safeguards must earn their place.** Each of six safeguards can be removed.
  A test fails if no schedule breaks without it, which shows the simulator can
  see the bug that safeguard prevents.
- **The models are held to PostgreSQL.** `conformance_test.go` runs one set of
  assertions against the modelled stores and against a real database.

The same package compiles to WebAssembly and runs the project page. CI rebuilds
`web/sim.wasm` and fails if the committed file differs.

## What it found

1. A slow worker's progress write reopened a saga that another worker had
   already finished. Recovery then requeued it forever. Terminal states are now
   final in the database.
2. An event that failed three times before its first claim was dead-lettered
   with nothing left to retry it. Recovery now also covers unclaimed orders.

Both were in code written to fix other bugs, and neither showed up in review.

## Consequences

- 100,000 schedules take under a minute on a laptop-class machine, so a timing
  bug is a seed number instead of a flaky test.
- The SQL itself is not simulated. Lock order, isolation and constraints are
  covered only by the PostgreSQL tests, and a model that is wrong in a way the
  conformance tests do not check would hide a bug.
- Not modelled: replica failover, clock skew, slow disks, Kafka data loss, or
  corrupted messages.
- Passing means no violation was found in the schedules that ran. It is not a
  proof.
- Services depend on store interfaces, and files that need sockets or SQL carry
  a `!js` build tag.

## Alternatives

- **More container tests.** Closest to production, but slow and not repeatable.
  They stay for the integration points the models leave out.
- **A TLA+ model.** It explores states exhaustively, but checks a description of
  the code. The bugs above were in the code.
- **Random sleeps under the race detector.** Finds data races, not a business
  rule broken by two correct transactions.
