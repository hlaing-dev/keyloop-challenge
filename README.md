# Unified Service Scheduler (Keyloop Challenge, Scenario A, Backend)

A Go REST API that books dealership service appointments. A booking is confirmed only when a **qualified technician** and a **service bay** are both free for the **whole** service duration, and the database guarantees that no technician or bay is ever double-booked, even under concurrent requests across many API replicas.

- System design: [`docs/SYSTEM_DESIGN.md`](docs/SYSTEM_DESIGN.md) (architecture, data flow, tech choices, observability, GenAI in design)
- API contract: [`api/openapi.yaml`](api/openapi.yaml) (OpenAPI 3) and the cURL walkthrough in [`scripts/smoke.sh`](scripts/smoke.sh)
- AI collaboration log: [`docs/ai-collaboration/LOG.md`](docs/ai-collaboration/LOG.md)

## Quick start

Prerequisites: Docker (with Compose v2). For tests: Go 1.26+ (`go` downloads the toolchain automatically from `go.mod`). The demo script needs `curl` and `jq`.

```bash
make run          # builds the image, starts Postgres + API on http://localhost:8080
make smoke        # runs the end-to-end cURL walkthrough against it
```

If port 8080 is taken: `API_PORT=8090 make run` and `API=http://localhost:8090 make smoke`.

The database is migrated and seeded on start-up with one dealership (Europe/London, 08:00 to 18:00), 2 bays, 3 technicians and 4 service types:

| Technician | Skills | | Service type | Duration | Needs |
|---|---|---|---|---|---|
| Alice | general, tyres | | Oil change | 60 min | general |
| Ben | general, ev | | Annual service | 120 min | general |
| Chloe | ev | | EV battery health check | 90 min | ev |
| | | | Tyre replacement | 45 min | tyres |

Demo IDs are in [`internal/seed/seed.go`](internal/seed/seed.go). The smoke script books on 2030-01-07; run `docker compose down -v` to reset the data before running it again.

## Tests

```bash
make test               # unit tests: domain rules, booking service, HTTP layer (no Docker needed)
make test-integration   # all of the above + real PostgreSQL tests (starts the db container)
make cover              # coverage with Postgres (currently ~88% of internal/...)
make lint               # go vet + gofmt
```

What the tests cover:

| Layer | File | Highlights |
|---|---|---|
| Domain (pure) | `internal/domain/domain_test.go` | Half-open interval overlap table, opening hours across DST and across a UTC date boundary, resource picking (technician bottleneck, bay bottleneck, unqualified staff), availability grid. |
| Booking service | `internal/booking/service_test.go` | Allocation order, back-to-back reuse, all validation errors, cancel frees capacity, the same vehicle cannot be booked into overlapping slots, a write conflict is reported as `503` (never as `no_capacity`) and not retried in the server, idempotency replay and misuse, 20 concurrent requests (one car each) produce exactly 2 bookings, a 25-request burst at a 10-technician, 10-bay dealership produces exactly 10. |
| HTTP | `internal/httpapi/server_test.go` | Full book/get/cancel flow, every error code and status, `Idempotency-Key` and `Idempotent-Replayed`, request ID echo and sanitising, `/readyz`, Prometheus counters. |
| PostgreSQL | `internal/store/postgres/postgres_test.go` | Migrations idempotent, seed matches the in-memory fixture, exclusion constraints (technician, bay, vehicle, back-to-back, cancelled rows ignored), **25 concurrent bookings through the real DB confirm exactly 2 with zero overlapping rows**, **a 25-request burst at a dealership with 10 technicians and 10 bays confirms exactly 10 (no request is refused while a pair is free)**, 10 concurrent requests for the same car confirm exactly 1, concurrent same-key requests create one appointment. |

Postgres tests run only when `TEST_DATABASE_URL` is set, so `go test ./...` works anywhere. CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs lint, all tests with `-race` against a Postgres service, and `govulncheck`.

## API at a glance

| Method and path | Purpose |
|---|---|
| `GET /v1/dealerships/{id}/availability?service_type_id=&date=YYYY-MM-DD` | Bookable start times (30-minute grid) for that local date |
| `POST /v1/appointments` | Book. `201` with the assigned technician and bay, `409 no_capacity` or `409 vehicle_already_booked`, `422` rule violations, `503 dealership_busy` (retry after a second). Optional `Idempotency-Key` header. |
| `GET /v1/appointments/{id}` | Read a booking |
| `POST /v1/appointments/{id}/cancel` | Cancel and release resources |
| `GET /healthz`, `/readyz`, `/metrics` | Liveness, readiness (DB ping), Prometheus |

Example:

```bash
curl -s -X POST http://localhost:8080/v1/appointments \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: my-request-1' \
  -d '{"dealership_id":"d1000000-0000-0000-0000-000000000001",
       "customer_id":"c1000000-0000-0000-0000-000000000001",
       "vehicle_id":"f1000000-0000-0000-0000-000000000001",
       "service_type_id":"a1000000-0000-0000-0000-000000000001",
       "start_time":"2030-01-07T10:00:00Z"}'
```

```json
{"id":"…","status":"confirmed","technician":{"id":"e1000000-…-0001","name":"Alice"},
 "service_bay":{"id":"b1000000-…-0001","name":"Bay 1"},
 "start_time":"2030-01-07T10:00:00Z","end_time":"2030-01-07T11:00:00Z", …}
```

Errors always look like `{"error":{"code":"no_capacity","message":"…","fields":{…}}}`.

## How double booking is prevented (short version)

1. Each booking runs in one short transaction that first takes a per-dealership advisory lock (`pg_advisory_xact_lock`). Bookings at the same dealership run one after another; different dealerships never wait for each other.
2. Inside the lock it reads the dealership's technicians and bays with their overlapping bookings and picks the first qualified technician and first bay that are both free (`domain.PickResources`), then inserts and commits. Because nothing else can book at that dealership in between, the read is never stale: if a pair is free, the booking gets it, and `409 no_capacity` means nothing is free.
3. Three Postgres `EXCLUDE USING gist (… WITH =, slot WITH &&)` constraints make an overlapping confirmed booking for the same technician, bay or vehicle impossible, whatever the application does. A vehicle clash returns `409 vehicle_already_booked`. If the lock is not free within 2 seconds the client gets `503 dealership_busy` with `Retry-After`.

Details, alternatives, and the two concurrency bugs found on the way (a deadlock, then refusals while capacity was free) are in [`docs/SYSTEM_DESIGN.md`](docs/SYSTEM_DESIGN.md#6-data-flow-booking-a-slot).

## Project layout

```
cmd/api/                  wiring, config, graceful shutdown
internal/domain/          pure rules: intervals, opening hours, allocation (no IO)
internal/booking/         use cases + Store port, allocation, idempotency
internal/store/postgres/  pgx adapter, migrations runner, integration tests
internal/store/memory/    in-memory adapter for fast tests
internal/httpapi/         routes, validation, error mapping, logging/metrics middleware
internal/seed/            demo IDs + in-memory fixture matching the SQL seed
migrations/               embedded SQL (schema with exclusion constraints, seed)
api/openapi.yaml          API contract
scripts/smoke.sh          end-to-end cURL demo
```

## Assumptions

Listed with reasons in [`docs/SYSTEM_DESIGN.md` section 2](docs/SYSTEM_DESIGN.md#2-assumptions-requirements-were-ambiguous). In short: technicians are qualified by skill tags; any bay fits any job; resources work the dealership's opening hours (no rosters); intervals are half-open; everything is stored in UTC and opening hours are checked in the dealership's time zone; the system (not the client) chooses technician and bay; customers and vehicles are pre-registered; no authentication in this demo (production design in section 9).

## AI Collaboration Narrative

**Setup.** I used Claude Code as the implementation agent, working in my terminal against this repository. I acted as the tech lead: I made the product and architecture decisions, set the order of work, defined what "done" meant for each step, and checked the output before moving on. The decision log is in [`docs/ai-collaboration/LOG.md`](docs/ai-collaboration/LOG.md).

**Strategy: decisions first, code second.**
1. *Scope.* I chose Scenario A, backend, in Go with PostgreSQL: it matches the services I build day to day, and the "bay and technician both free" rule plus double booking under concurrency is the hard part worth showing.
2. *Ambiguities before design.* The agent listed the unclear requirements with proposed assumptions (half-open intervals, UTC storage with dealership time zones, skills-based qualification); I reviewed them before any design was written.
3. *Design gate.* I approved the design document before implementation started. The key decision was to put the no-double-booking guarantee in the database (exclusion constraints) rather than in application code.
4. *Inside-out with tests at each layer.* Pure domain rules first, then the service against an in-memory store, then PostgreSQL, then HTTP. Tests were written with each layer, and I required a real-database test for every concurrency claim.

**Verification: how I checked the agent's work.**
- *Real database, real concurrency.* All in-memory tests passed, but the 25-way race test against real PostgreSQL failed with `deadlock detected`. The in-memory store could not reproduce PostgreSQL's locking. I traced the cause (inserts clashing on both exclusion constraints wait on each other), compared three fixes and chose a per-dealership advisory lock around the insert only. Lesson: a passing fake is not evidence for concurrency behaviour.
- *Questioning the trade-off.* That first fix still read capacity outside the lock and retried up to 3 times on a clash. Reviewing it, I asked what happens in a burst: every request picks the same "first free" pair, so after 3 lost races people are refused while technicians and bays are still free. I had a test written first, a 25-request burst at a dealership with 10 technicians and 10 bays: on real PostgreSQL it confirmed only 4 and refused 21. The in-memory version of the same test passed, the fake again hiding the problem. The fix reads and picks inside the dealership lock, which removed the retry loop entirely; the test now confirms exactly 10. Moving the read back outside the lock on purpose makes it fail again.
- *Mutation testing.* I had each domain rule broken on purpose to confirm a test fails. Ignoring the dealership time zone was **not** caught, because in London the UTC and local dates always match during opening hours. I added a Los Angeles case that crosses the UTC date boundary.
- *Reading real output.* I ran the stack in Docker and read the actual logs and responses. That caught a duplicated `request_id` and nanosecond durations in the logs, which no test checked.
- *Repetition and race detector.* Concurrency tests run with `-race` and were repeated 10 times to rule out flakiness. A SQL self-join in the test asserts that no overlapping confirmed rows exist.

**Ownership.** I can explain every choice in this repository and its trade-off: exclusion constraints over `SELECT ... FOR UPDATE` or `SERIALIZABLE`; bookings serialized per dealership with the capacity read inside the lock, while availability reads stay lock-free; half-open intervals; idempotency keys compared against the original request. Where an earlier version was wrong (deadlock under contention, refusals while capacity was free, a missing time zone test, log fields), the fix and the reason are in the log.

## What I would do next

OpenTelemetry tracing (the request ID and middleware seam are ready), technician rosters and bay capabilities, suggesting the nearest free slots in the `409` response, an outbox for `AppointmentConfirmed` events, authentication with dealership-scoped access, and load testing the per-dealership lock (k6).
