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

Then open **http://localhost:8080/docs** to try every endpoint in the browser (Swagger UI, "Try it out"). The page is served by the API itself and calls the port it was opened on; the contract it reads is at `/openapi.yaml`. An editor's OpenAPI preview works too: choose the `http://localhost:{port}` server and enter the port. Local browser tools are allowed by CORS through `CORS_ALLOWED_ORIGINS` in docker-compose (localhost only; never `*`).

If port 8080 is taken: `API_PORT=8090 make run`, then `API=http://localhost:8090 make smoke` and http://localhost:8090/docs.

The API migrates the schema on start-up. Docker Compose also sets `SEED_DEMO_DATA=true`, which loads demo data (never part of the migrations, so a production database never gets it): one dealership (Europe/London, 08:00 to 18:00), 2 bays, 3 technicians and 4 service types:

| Technician | Skills | | Service type | Duration | Needs |
|---|---|---|---|---|---|
| Alice | general, tyres | | Oil change | 60 min | general |
| Ben | general, ev | | Annual service | 120 min | general |
| Chloe | ev | | EV battery health check | 90 min | ev |
| | | | Tyre replacement | 45 min | tyres |

Demo IDs are in [`migrations/demo/seed.sql`](migrations/demo/seed.sql) and [`internal/testfixture/seed.go`](internal/testfixture/seed.go). The smoke script books on 2030-01-07; run `docker compose down -v` to reset the data before running it again.

## Tests

```bash
make test               # unit tests: domain rules, booking service, HTTP layer (no Docker needed;
                        # the race detector needs a C compiler on Linux, e.g. gcc)
make test-integration   # all of the above + real PostgreSQL tests (starts the db container)
make cover              # coverage with Postgres (currently 90.7% of internal/...)
make lint               # go vet + gofmt
```

What the tests cover:

| Layer | File | Highlights |
|---|---|---|
| Domain (pure) | `internal/domain/domain_test.go` | Half-open interval overlap table, opening hours across both DST changes and across a UTC date boundary, resource picking (technician bottleneck, bay bottleneck, unqualified staff), availability grid. |
| Booking service | `internal/booking/service_test.go` | Reference data sorted by name; the day schedule follows the dealership's own day (a Los Angeles booking at 17:00 Monday is on Monday, although it is Tuesday in UTC), filters by status and orders by start time; an unknown customer is a 404, not an empty list. Allocation order, back-to-back reuse, all validation errors, cancel frees capacity, the same vehicle cannot be booked into overlapping slots, a write conflict is reported as `503` (never as `no_capacity`) and not retried in the server, idempotency replay and misuse, keys scoped per customer, concurrent retries get the original booking even when it took the last free pair, 20 concurrent requests (one car each) produce exactly 2 bookings, a 25-request burst at a 10-technician, 10-bay dealership produces exactly 10. |
| HTTP | `internal/httpapi/*_test.go` | Request validation in the DTOs (every bad input reported at once, with a pointer to it; whole-minute start times), RFC 9457 problem responses (content type, documented `type`, specific `detail`, `request_id`; every code has a section in `docs/errors.md`), booking and reading return byte-for-byte the same body, a vehicle clash names the blocking appointment, full book/get/cancel flow, every error code and status, JSON 404/405 for unknown routes and methods, `Idempotency-Key` and `Idempotent-Replayed`, request ID echo and sanitising, panic recovery (including after the response started), client disconnects not counted as 500s, `/readyz`, Prometheus counters. The handlers depend on a small `BookingService` interface, so a fake service can be plugged in. |
| PostgreSQL | `internal/store/postgres/postgres_test.go` | Migrations idempotent, seed matches the in-memory fixture, exclusion constraints (technician, bay, vehicle, back-to-back, cancelled rows ignored), **25 concurrent bookings through the real DB confirm exactly 2 with zero overlapping rows**, **a 25-request burst at a dealership with 10 technicians and 10 bays confirms exactly 10 (no request is refused while a pair is free)**, 10 concurrent requests for the same car confirm exactly 1, concurrent same-key requests create one appointment (also when only one pair is free), technician and bay must belong to the booking's dealership, lock and statement timeouts become `503` on reads and writes, a stuck dealership holds at most its writer limit of pool connections while others book normally, start-up survives another replica migrating for longer than the request lock timeout. Each concurrency, timeout and idempotency test was checked by breaking the code on purpose and seeing it fail. |

Postgres tests run only when `TEST_DATABASE_URL` is set (they show as skipped otherwise), and refuse any database whose name does not end in `_test`, because they reset the schema. CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs gofmt and `go vet`, staticcheck, all tests with `-race` against a Postgres service, `govulncheck` and a container build. Actions are pinned to commit SHAs, tools and base images to exact versions or digests.

## API at a glance

The journey a client app or a service desk follows: pick a dealership, a service and the customer's car, see the free times, book, then see it on the day's schedule.

| Method and path | Purpose |
|---|---|
| `GET /v1/dealerships` | Dealerships with time zone and opening hours |
| `GET /v1/service-types` | Services with duration and the skill a technician needs |
| `GET /v1/customers/{id}/vehicles` | The customer's cars |
| `GET /v1/dealerships/{id}/availability?service_type_id=&date=YYYY-MM-DD` | Bookable start times (30-minute grid) for that local date |
| `POST /v1/appointments` | Book. `201` with the assigned technician and bay, `409 no_capacity` or `409 vehicle_already_booked`, `422` rule violations, `503 temporarily_unavailable` (retry after a second). Optional `Idempotency-Key` header, scoped per customer. Start times are whole minutes. |
| `GET /v1/appointments/{id}` | Read a booking. Booking, reading and cancelling return exactly the same representation. |
| `POST /v1/appointments/{id}/cancel` | Cancel and release resources (`status` becomes `cancelled`) |
| `GET /v1/dealerships/{id}/appointments?date=YYYY-MM-DD[&status=]` | The service desk's day: every appointment on that local date, in start order |
| `GET /v1/customers/{id}/appointments` | The customer's bookings |
| `GET /healthz`, `/readyz`, `/metrics` | Liveness, readiness (DB ping), Prometheus |

Customers and vehicles are created by the systems that own them (a CRM or DMS, assumption A7), so this API reads them but does not create them. Customer IDs would come from authentication in production.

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

```
HTTP/1.1 201 Created
Location: /v1/appointments/f8df…

{
  "id": "f8df…", "status": "confirmed",
  "dealership": { "id": "d100…0001", "time_zone": "Europe/London" },
  "customer_id": "c100…0001", "vehicle_id": "f100…0001",
  "service_type": { "id": "a100…0001", "name": "Oil change", "duration_minutes": 60 },
  "technician": { "id": "e100…0001", "name": "Alice" },
  "service_bay": { "id": "b100…0001", "name": "Bay 1" },
  "start_time": "2030-01-07T10:00:00Z", "end_time": "2030-01-07T11:00:00Z",
  "created_at": "2026-12-01T14:00:37Z"
}
```

Successful responses are the resource itself; clients check the HTTP status. Errors follow [RFC 9457 Problem Details](https://www.rfc-editor.org/rfc/rfc9457) as `application/problem+json`, with a `type` link to [`docs/errors.md`](docs/errors.md), a stable `code` to switch on, a `detail` about this occurrence and the `request_id` from the server log:

```
HTTP/1.1 409 Conflict
Content-Type: application/problem+json

{
  "type": "https://github.com/hlaing-dev/keyloop-challenge/blob/main/docs/errors.md#vehicle_already_booked",
  "title": "Vehicle already booked",
  "status": 409,
  "detail": "The vehicle already has confirmed appointment e699… from 2030-01-07T10:30:00Z to 2030-01-07T11:30:00Z.",
  "code": "vehicle_already_booked",
  "conflicting_appointment_id": "e699…",
  "request_id": "6f1c…"
}
```

Validation errors list every invalid input at once, each with a JSON Pointer into the body (`"pointer": "#/start_time"`), a `parameter` or a `header`.

## How double booking is prevented (short version)

1. Each booking runs in one short transaction that first takes a per-dealership advisory lock (`pg_advisory_xact_lock`). Bookings at the same dealership run one after another. So that a burst at one dealership cannot use up the shared connection pool, each API process lets at most 4 bookings per dealership hold a connection; the rest wait in memory (up to 2 seconds) for their turn.
2. Inside the lock it first checks the idempotency key, so a retried request gets its original booking even if that booking took the last free slot. Then it reads the dealership's technicians and bays with their overlapping bookings and picks the first qualified technician and first bay that are both free (`domain.PickResources`), then inserts and commits. Because nothing else can book at that dealership in between, the read is never stale: if a pair is free, the booking gets it, and `409 no_capacity` means nothing is free.
3. Three Postgres `EXCLUDE USING gist (… WITH =, slot WITH &&)` constraints make an overlapping confirmed booking for the same technician, bay or vehicle impossible, whatever the application does. A vehicle clash returns `409 vehicle_already_booked`. If a booking waits more than 2 seconds for a writer slot, or 2 more for the dealership lock, or a statement runs past 5 seconds, the client gets `503 temporarily_unavailable` with `Retry-After`.

Details, alternatives, and the two concurrency bugs found on the way (a deadlock, then refusals while capacity was free) are in [`docs/SYSTEM_DESIGN.md`](docs/SYSTEM_DESIGN.md#6-data-flow-booking-a-slot).

## Project layout

```
cmd/api/                  wiring, config, graceful shutdown
internal/domain/          pure rules: intervals, opening hours, allocation (no IO)
internal/booking/         ports.go (Store, Metrics: what the use cases need), service.go (Book, Cancel, Get, Availability)
internal/store/postgres/  pgx adapter, migrations runner, demo seeding, integration tests
internal/store/memory/    in-memory adapter for fast tests
internal/httpapi/         server.go (routes), dto.go (wire types + validation), handlers.go,
                          errors.go (RFC 9457 problems, status mapping), middleware.go, metrics.go, logging.go
internal/testfixture/     demo IDs + in-memory fixture matching the demo seed (tests only)
migrations/               embedded schema migrations (exclusion constraints, tenant integrity)
migrations/demo/          demo data, loaded only when SEED_DEMO_DATA=true
api/openapi.yaml          API contract
scripts/smoke.sh          end-to-end cURL demo
```

## Assumptions

Listed with reasons in [`docs/SYSTEM_DESIGN.md` section 2](docs/SYSTEM_DESIGN.md#2-assumptions-requirements-were-ambiguous). In short: technicians are qualified by skill tags; any bay fits any job; resources work the dealership's opening hours (no rosters); intervals are half-open; everything is stored in UTC and opening hours are checked in the dealership's time zone; the system (not the client) chooses technician and bay; customers and vehicles are pre-registered; no authentication in this demo (production design in section 9).

## AI Collaboration Narrative

**Setup.** I used Claude Code as the implementation agent, working in my terminal against this repository. I acted as the tech lead: I made the product and architecture decisions, set the order of work, defined what "done" meant for each step, and checked the output before moving on. The decision log is in [`docs/ai-collaboration/LOG.md`](docs/ai-collaboration/LOG.md).

**Agent setup.** The agent runs commands with my permissions, so I treat what it loads as supply chain: no third-party plugin packs, only instructions I wrote and reviewed myself, and risky experiments in a sandbox. The same rule applies to the repository: dependencies, CI actions, tools and base images are pinned to exact versions, commits or digests, and CI runs a vulnerability scan.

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
- *Review against the brief.* A separate session, asked to check the repository against every requirement, found that one car could be booked into two bays at the same time. A third exclusion constraint (`no_vehicle_overlap`, migration 003) and `409 vehicle_already_booked` fixed it, with a concurrent same-vehicle test. The same review found that the design promised timeouts the code did not set; they are now set and tested.
- *Independent code review.* Near the end, a fresh agent with no knowledge of how the code was written reviewed it as a senior Go reviewer, from the code alone. It found an idempotency race (a retry could be told "no capacity" when its own booking had taken the last free pair), migrations running under the request timeouts, one busy dealership able to exhaust the shared connection pool, demo data inside the migrations, global instead of per-customer idempotency keys, and two comments of mine that described a deadlock that cannot happen. Each fix came with a test that fails without it.
- *Repetition and race detector.* Concurrency tests run with `-race` and were repeated 10 times to rule out flakiness. A SQL self-join in the test asserts that no overlapping confirmed rows exist.

**Ownership.** I can explain every choice in this repository and its trade-off: exclusion constraints over `SELECT ... FOR UPDATE` or `SERIALIZABLE`; bookings serialized per dealership with the capacity read inside the lock, while availability reads stay lock-free; half-open intervals; idempotency keys compared against the original request. Where an earlier version was wrong (deadlock under contention, a vehicle in two bays, refusals while capacity was free, an idempotency race when capacity ran out, a missing time zone test, log fields), the fix and the reason are in the log.

## What I would do next

OpenTelemetry tracing (the request ID and middleware seam are ready), technician rosters and bay capabilities, suggesting the nearest free slots in the `409` response, an outbox for `AppointmentConfirmed` events, authentication with dealership-scoped access, and load testing the per-dealership lock (k6).
