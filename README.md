# Unified Service Scheduler (Keyloop Challenge, Scenario A, Backend)

A Go REST API that books dealership service appointments. A booking is confirmed only when a **qualified technician** and a **service bay** are both free for the **whole** service duration, and the database guarantees that no technician or bay is ever double-booked, even under concurrent requests across many API replicas.

- System design: [`docs/SYSTEM_DESIGN.md`](docs/SYSTEM_DESIGN.md) (architecture, data flow, tech choices, observability, GenAI in design)
- API contract: [`api/openapi.yaml`](api/openapi.yaml) (OpenAPI 3) and the cURL walkthrough in [`scripts/smoke.sh`](scripts/smoke.sh)
- AI collaboration log: [`docs/ai-collaboration/LOG.md`](docs/ai-collaboration/LOG.md)

## Try it in 2 minutes

Prerequisites: Docker (with Compose v2). For the tests: Go 1.26+ (`go` fetches the exact toolchain from `go.mod`). The walkthrough needs `curl` and `jq`.

```bash
make run          # Postgres + API on http://localhost:8080 (port taken? API_PORT=8090 make run)
make smoke        # the whole booking journey over HTTP, every status checked (PAUSE=1 to step through)
make race         # three races, requests sent at the same moment (or one: race-car, race-capacity, race-retry)
```

Then open **http://localhost:8080/docs**: pick any endpoint, press **Try it out**, then **Execute**. Every field is already filled in with the demo data. The page is served by the API itself and calls the address it was opened on; the contract it reads is [`api/openapi.yaml`](api/openapi.yaml), also at `/openapi.yaml`. An editor's OpenAPI preview works too (choose the `http://localhost:{port}` server); local browser tools are allowed by CORS through `CORS_ALLOWED_ORIGINS` in docker-compose (localhost only, never `*`).

**Demo data.** The API migrates the schema on start-up; docker-compose also sets `SEED_DEMO_DATA=true`, which loads demo data (never part of the migrations, so a production database never gets it): one dealership in Bristol (Europe/London, 08:00 to 18:00), 2 bays, 3 technicians, 4 service types, 2 customers with one car each (Jane: Volkswagen Golf; Tom: Toyota Corolla), and one appointment with a fixed ID (`0a000000-…-0001`, Jane, Tuesday 22 Jan 2030) so reading and cancelling work from `/docs` without typing. A second dealership, Manchester, exists for `make race`: 3 bays, 3 technicians who can all do an oil change (Dan, Eva, Finn), and a fleet customer, Northwind Leasing, with 10 cars.

| Technician | Skills | | Service type | Duration | Needs |
|---|---|---|---|---|---|
| Alice | general, tyres | | Oil change | 60 min | general |
| Ben | general, ev | | Annual service | 120 min | general |
| Chloe | ev | | EV battery health check | 90 min | ev |
| | | | Tyre replacement | 45 min | tyres |

`make race` runs three races, one per safety layer. Each lists every request with its answer, then prints the rows straight from the PostgreSQL `appointment` table and fails unless they are exactly right (CI runs all three on every push):

| Command | Sent at the same moment | Must end with |
|---|---|---|
| `make race-car` | the same car, 20 times | 1 booked, 19 `vehicle_already_booked`, 1 row |
| `make race-capacity` | 10 fleet cars, Manchester (3 technicians, 3 bays) | 3 booked with 3 different technicians and bays, 7 `no_capacity`, 3 rows |
| `make race-retry` | the same booking 20 times, one `Idempotency-Key` | 1 new + 19 replays, all the same appointment ID, 1 row |

They book Wednesday 2030-01-09; rerun with `DATE=2030-01-16 make race`.

The walkthrough books on Monday 2030-01-07. To run it again without resetting the data, pass another Monday (`DATE=2030-01-14 make smoke`), or reset with `docker compose down -v`.

## Tests

```bash
make test               # unit tests: domain, booking service, HTTP layer (no Docker; -race needs a C compiler on Linux)
make test-integration   # the above + real PostgreSQL tests (starts the db container)
make cover              # coverage with PostgreSQL (currently 91.1% of internal/...)
make lint               # go vet + gofmt
```

Both test commands print a short report, one line per layer, and finish with the totals (full output in `test-output.log`):

```text
  PASS  Booking service (book, cancel, availability, replays)            34 passed
  PASS  Domain rules (opening hours, picking a technician and bay)       29 passed
  PASS  HTTP API (validation, errors, headers, contract, docs)           46 passed
  PASS  Real PostgreSQL (constraints, concurrency, races)                28 passed

ALL TESTS PASSED  137 passed, 0 failed
```

A failing test is listed by name under its layer, followed by its error output. `make test` without PostgreSQL shows the database tests as skipped.

| Layer | Highlights |
|---|---|
| Domain (`internal/domain`) | Half-open overlaps; opening hours and the local day across both DST changes and a UTC date boundary; resource picking. |
| Booking service (`internal/booking`) | Allocation, every validation error, idempotency (replay, misuse, per customer, retries racing for the last free pair), cancel rules, the day schedule in the dealership's own day, paging, 20 and 25 concurrent requests. |
| HTTP (`internal/httpapi`) | Every status and error code as RFC 9457 problems; validation pointers; body and header limits; POST and GET return byte-for-byte the same body; CORS; `/docs`; panic recovery. Every route is in `openapi.yaml` and every error code in `docs/errors.md`, or a test fails. |
| PostgreSQL (`internal/store/postgres`) | **25 concurrent bookings confirm exactly the free capacity with zero overlapping rows**; a 10-technician burst books all 10; the exclusion constraints; lock and statement timeouts become `503`; the per-dealership connection limit; migrations under concurrent start-up. |
| End to end (`scripts/smoke.sh`) | The full journey against the Docker stack, each step's status checked; CI runs it on every push. |

The key concurrency, timeout and idempotency tests were checked by breaking the code on purpose and seeing them fail (see the log). PostgreSQL tests run only when `TEST_DATABASE_URL` is set (they show as skipped otherwise) and refuse a database whose name does not end in `_test`, because they reset the schema. CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs gofmt and `go vet`, staticcheck, all tests with `-race` against PostgreSQL, `govulncheck`, and the end-to-end walkthrough on the Docker stack. Actions are pinned to commit SHAs, tools and base images to exact versions or digests.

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
| `POST /v1/appointments/{id}/cancel` | Cancel and release resources (`status` becomes `cancelled`); not once the appointment has started (`422 appointment_started`) |
| `GET /v1/dealerships/{id}/appointments?date=YYYY-MM-DD[&status=]` | The service desk's day: every appointment on that local date, in start order |
| `GET /v1/customers/{id}/appointments[?limit=&cursor=]` | The customer's bookings, a page at a time (`next_cursor` fetches the next page) |
| `GET /healthz`, `/readyz`, `/metrics` | Liveness, readiness (DB ping), Prometheus |
| `GET /docs`, `/openapi.yaml` | Interactive documentation, and the contract it reads |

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
internal/booking/         ports.go (Store, Metrics: what the use cases need), service.go (Book, Cancel, Get,
                          Availability), queries.go (reference data, day schedule, customer's bookings)
internal/store/postgres/  pgx adapter, migrations runner, demo seeding, integration tests
internal/store/memory/    in-memory adapter for fast tests
internal/httpapi/         server.go (routes), dto.go (wire types + validation), handlers.go,
                          errors.go (RFC 9457 problems, status mapping), middleware.go, cors.go, docs.go,
                          metrics.go, logging.go
internal/testfixture/     demo IDs + in-memory fixture matching the demo seed (tests only)
migrations/               embedded schema migrations (002 was the old demo seed, now in migrations/demo/;
                          numbers are never reused)
migrations/demo/          demo data, loaded only when SEED_DEMO_DATA=true
api/openapi.yaml          API contract
scripts/smoke.sh          end-to-end cURL demo
```

## Assumptions

Listed with reasons in [`docs/SYSTEM_DESIGN.md` section 2](docs/SYSTEM_DESIGN.md#2-assumptions-requirements-were-ambiguous). In short: technicians are qualified by skill tags; any bay fits any job; resources work the dealership's opening hours (no rosters); intervals are half-open; everything is stored in UTC and opening hours are checked in the dealership's time zone; the system (not the client) chooses technician and bay; customers and vehicles are pre-registered; an appointment can be cancelled only before it starts; no authentication in this demo (production design in section 9).

## AI Collaboration Narrative

**Setup.** I used Claude Code as the implementation agent, working in my terminal against this repository. I acted as the tech lead: I made the product and architecture decisions, set the order of work, defined what "done" meant for each step, and checked the output before moving on. The decision log is in [`docs/ai-collaboration/LOG.md`](docs/ai-collaboration/LOG.md).

**Agent setup.** Implementation ran in Claude Code in my terminal; every review ran in a separate, fresh session that was given only the code or the brief, not my reasoning. The agent runs commands with my permissions, so I treat what it loads as supply chain: no third-party plugin packs, only instructions I wrote myself. The same rule applies to the repository: dependencies, CI actions, tools and base images are pinned to exact versions, commits or digests, and CI runs a vulnerability scan.

**Strategy: decisions first, code second.**
1. *Scope.* Out of the options, I picked the service booking challenge because it looks simple on the surface, but it hides a hard problem: many people competing for the same limited slot at the same time. If you get that wrong, it doesn't just show an error. A real customer shows up and nobody is ready for them. I wanted to solve that properly. (Scenario A, backend, in Go with PostgreSQL.)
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
- *Final reviews.* Before submitting, two more fresh sessions reviewed the work: one as a staff-level Go reviewer, one as a hiring panel scoring the brief's four criteria. They found real gaps (non-ASCII idempotency keys and cancel timeouts ending as 500s, cancelling an appointment that had already started, an unbounded customer list, a demo script that checked no statuses, and a false claim in my own log), which I fixed with tests. I disagreed where it did not apply: `/metrics` stays on the API port here and moves to an internal port in production (section 9 of the design).
- *Repetition and race detector.* Concurrency tests run with `-race` and were repeated 10 times to rule out flakiness. A SQL self-join in the test asserts that no overlapping confirmed rows exist.

**Ownership.** I can explain every choice in this repository and its trade-off: exclusion constraints over `SELECT ... FOR UPDATE` or `SERIALIZABLE`; bookings serialized per dealership with the capacity read inside the lock, while availability reads stay lock-free; half-open intervals; idempotency keys compared against the original request. Where an earlier version was wrong (deadlock under contention, a vehicle in two bays, refusals while capacity was free, an idempotency race when capacity ran out, a missing time zone test, log fields), the fix and the reason are in the log.

## What I would do next

OpenTelemetry tracing (the request ID and middleware seam are ready), technician rosters and bay capabilities, suggesting the nearest free slots in the `409` response, an outbox for `AppointmentConfirmed` events, authentication with dealership-scoped access, and load testing the per-dealership lock (k6).
