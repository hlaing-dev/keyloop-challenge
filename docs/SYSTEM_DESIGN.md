# System Design: Unified Service Scheduler (Scenario A)

Author: Hlaing Min Thein
Scope implemented: **Backend** (Go REST API + PostgreSQL). The client layer is stubbed with an OpenAPI contract and cURL examples.

## 1. Problem and goals

Dealerships book service appointments by phone and spreadsheet. Two resources are scarce at the same time: a **service bay** and a **qualified technician**. A booking is only valid if both are free for the *whole* service duration.

Goals for this service:

1. Accept a booking request for a vehicle, service type and dealership at a desired start time.
2. Check, in real time, that a bay and a qualified technician are both free for `[start, start + duration)`.
3. On success, persist a confirmed `Appointment` linking customer, vehicle, technician and bay.
4. **Never double-book** a bay or technician, even when two requests race for the last slot.

Non-goals (for this challenge): authentication UI, payments, notifications, technician shift rosters, multi-day jobs.

## 2. Assumptions (requirements were ambiguous)

| # | Assumption | Why |
|---|---|---|
| A1 | Each `ServiceType` has a fixed `duration_minutes` and a `required_skill` (for example `ev`, `general`, `tyres`). A technician is *qualified* if their skill set contains that skill. | "Qualified technician" needs a concrete rule; skills are the simplest model that matches how workshops work. |
| A2 | Any bay at the dealership can host any service type. | Keeps the model small. Bay capabilities (lift, EV charger) is a listed extension, same pattern as technician skills. |
| A3 | Technicians and bays belong to exactly one dealership and are available during the dealership's opening hours. No rosters, breaks or leave. | Rosters are a separate product; opening hours are enough to make availability realistic. |
| A4 | Intervals are half-open `[start, end)`. A job ending 10:00 does not clash with one starting 10:00. | Standard for back-to-back scheduling; avoids off-by-one clashes. |
| A5 | All times are stored and returned in UTC (RFC 3339). Each dealership stores an IANA time zone used to evaluate opening hours. | Avoids DST bugs; clients localise for display. |
| A6 | The client asks for a *time*, not a specific technician or bay. The system picks resources. | Matches "request a service appointment ... at a desired time". |
| A7 | Customers and vehicles are pre-registered (seeded here) and only read through this API; the vehicle must belong to the customer. Dealerships, technicians, bays and service types are reference data, also read-only here. | Customer, vehicle and master-data management belong to other bounded contexts (CRM, DMS). The scheduler needs to read them so a client can book without knowing IDs in advance. |
| A8 | Cancelling an appointment frees its resources (status `cancelled`, row kept for audit). | Needed to show that capacity comes back; deleting history is bad practice. |
| A9 | No auth in the demo. Production would put the API behind an API gateway with OIDC/JWT and dealership-scoped RBAC. | Time-boxed challenge; called out explicitly in section 9. |
| A10 | A vehicle can have only one confirmed appointment at any instant, across all dealerships. An overlapping request gets `409 vehicle_already_booked`. | A car cannot be in two bays at once. A third exclusion constraint, `no_vehicle_overlap`, enforces it, so it also holds under concurrency. |
| A11 | `Idempotency-Key` is scoped per customer: two customers may use the same key. | Keys are chosen by clients; a global key space would let unrelated clients collide and reveal that a key exists. |
| A12 | Start times are whole minutes (no seconds). Any minute is accepted; the 30-minute grid is what availability *suggests*, not a rule. | Seconds would fragment capacity and would not survive storage precisely, which would break idempotent retries. Advisors sometimes book 10:15. |
| A13 | An appointment can be cancelled only before it starts. Cancelling twice answers `409 already_cancelled`, which a retrying client can treat as done. | Once work has started, the day's record must stay as it happened; freeing capacity in the past would be meaningless. |

## 3. Architecture

![Architecture: scheduler-api components, PostgreSQL and Prometheus](diagrams/architecture.png)

*Diagram source: [`diagrams/architecture.mmd`](diagrams/architecture.mmd) (Mermaid).*

Layering is **ports and adapters**: the domain package has no imports from HTTP or SQL, so the business rules are unit-tested without a database.

### Components

| Component | Role |
|---|---|
| `cmd/api` | Wiring: config from env, DB pool, migrations, optional demo data (`SEED_DEMO_DATA=true`), HTTP server, graceful shutdown. |
| `internal/httpapi` | Transport only, one file per job: routes (Go 1.22+ `net/http` patterns, JSON 404/405 for unknown routes), DTOs that validate themselves, handlers, the error envelope and status mapping, middleware (request ID, deadline, panic recovery, access log, metrics). Handlers depend on a small `BookingService` interface defined here. |
| `internal/booking` | Use cases: `Availability`, `Book`, `Cancel`, `Get` (`service.go`), and the reads in `queries.go`: `Dealerships`, `ServiceTypes`, `CustomerVehicles`, `CustomerAppointments`, `DaySchedule`. Owns the allocation policy (passed to the store's atomic `Reserve`) and idempotency. Depends on a `Store` interface. |
| `internal/domain` | Pure types and rules: `Interval.Overlaps`, opening-hours check, `PickResources` (choose a free qualified technician and free bay from candidates + busy intervals). |
| `internal/store/memory` | In-memory `Store` with the same no-overlap rules and the same atomic read-pick-insert (under a mutex), used by fast service and HTTP tests. |
| `internal/store/postgres` | `Store` implementation using pgx. `Reserve` runs one short transaction per booking: per-dealership advisory lock, idempotency check, capacity read, pick, insert. At most 4 bookings per dealership hold a pooled connection per process; the rest wait in memory. Translates `23P01` on `no_vehicle_overlap` into `domain.ErrVehicleAlreadyBooked`, `55P03` (lock timeout) and `57014` (statement timeout) into `domain.ErrUnavailable`, and `23P01` on the technician or bay constraint or `40P01` into `domain.ErrConflict`, a safety net the lock makes unreachable. |
| `migrations/` | Embedded schema migrations, applied on start-up on a dedicated connection without the request timeouts. Demo data lives separately in `migrations/demo/` and is never applied as a migration. |
| PostgreSQL | System of record. Three `EXCLUDE USING gist` constraints make overlapping confirmed bookings for the same bay, technician or vehicle **impossible at the data layer**. |

## 4. Data model

![Data model](diagrams/data-model.png)

*Diagram source: [`diagrams/data-model.mmd`](diagrams/data-model.mmd) (Mermaid).*

The key constraint:

```sql
ALTER TABLE appointment ADD CONSTRAINT no_technician_overlap
  EXCLUDE USING gist (technician_id WITH =, slot WITH &&) WHERE (status = 'confirmed');
ALTER TABLE appointment ADD CONSTRAINT no_bay_overlap
  EXCLUDE USING gist (bay_id WITH =, slot WITH &&) WHERE (status = 'confirmed');
ALTER TABLE appointment ADD CONSTRAINT no_vehicle_overlap
  EXCLUDE USING gist (vehicle_id WITH =, slot WITH &&) WHERE (status = 'confirmed');
```

`slot` is a `tstzrange` with `[)` bounds, matching assumption A4.

## 5. API (summary, full contract in `api/openapi.yaml`)

| Method and path | Purpose | Success | Errors |
|---|---|---|---|
| `GET /v1/dealerships` | Dealerships with time zone and opening hours. | 200 | |
| `GET /v1/service-types` | Services with duration and required skill. | 200 | |
| `GET /v1/customers/{id}/vehicles` | The customer's vehicles. | 200 | 400, 404 |
| `GET /v1/dealerships/{id}/appointments?date=YYYY-MM-DD[&status=]` | The service desk's day: appointments on that local date (local midnight to midnight, so 23 or 25 hours on clock-change days), ordered by start and technician. Not paginated: tens per day. | 200 | 400, 404 |
| `GET /v1/customers/{id}/appointments?limit=&cursor=` | The customer's appointments, any status, a page at a time: keyset paging on (start, id) with an opaque `next_cursor`, served by the index in migration 006. | 200 | 400, 404 |
| `GET /v1/dealerships/{id}/availability?service_type_id=&date=YYYY-MM-DD` | List start times on that local date where a qualified technician and a bay are both free (30-minute grid). | 200 | 400, 404 |
| `POST /v1/appointments` | Book: `{dealership_id, customer_id, vehicle_id, service_type_id, start_time}`. Optional `Idempotency-Key` header (per customer). Whole-minute start times. | 201 + appointment | 400, 404, 409 `no_capacity` or `vehicle_already_booked`, 413, 415, 422 `outside_opening_hours`, `start_in_past`, `vehicle_not_owned_by_customer`, `idempotency_key_reused` or `service_not_offered`, 503 `temporarily_unavailable` |
| `GET /v1/appointments/{id}` | Read a booking. | 200 | 400, 404 |
| `POST /v1/appointments/{id}/cancel` | Cancel and release resources, only before the appointment starts (A13). | 200 | 400, 404, 409 `already_cancelled`, 422 `appointment_started` |
| `GET /healthz`, `GET /readyz` | Liveness, readiness (DB ping). | 200 | 503 |
| `GET /metrics` | Prometheus metrics. | 200 | |

The contract is served by the API at `/openapi.yaml` and as interactive documentation at `/docs` (Swagger UI, pinned to one version with Subresource Integrity hashes and a Content-Security-Policy that allows only that version's folder; it points "Try it out" at the origin it was loaded from, so no CORS is needed). A test checks every registered route is in the contract. Browser tools on other origins (an editor's Swagger preview, a local frontend) are allowed by CORS only for the origins listed in `CORS_ALLOWED_ORIGINS`: docker-compose lists `http://localhost:*` and `http://127.0.0.1:*` for local work; production lists its real frontends and never `*`; with nothing configured, CORS is off. The contract's first server is `http://localhost:{port}`, so a tool can point at whatever port the API runs on; `/docs` replaces it with its own origin.

Reads use the same indexes as the writes: the customer list uses the unique `(customer_id, idempotency_key)` index, and the day schedule a GiST index on `(dealership_id, slot)` (migration 005). Every list is wrapped in a named field (`{"appointments": [...]}`), never a bare array, so fields can be added later without breaking clients.

Response conventions:

- **Success is the resource itself**, with no envelope; clients check the HTTP status. Booking (201, with `Location`), reading (200) and cancelling (200) return exactly the same representation of an appointment, including the dealership's time zone and the service name and duration, so a client can show it without further calls. `created_at` is stored in whole seconds so every read returns the same value as the booking did.
- **Errors follow RFC 9457** (`application/problem+json`): a `type` link to [`errors.md`](errors.md), a stable `code` for clients to switch on, a `detail` about this occurrence (which entity is missing, which slot is full, which appointment the vehicle already has), and the `request_id` that finds the request in the logs. Validation errors list every invalid input with a JSON Pointer, parameter or header name. A test checks that every code has a section in `errors.md`.

## 6. Data flow: booking a slot

![Booking a slot: sequence](diagrams/booking-sequence.png)

*Diagram source: [`diagrams/booking-sequence.mmd`](diagrams/booking-sequence.mmd) (Mermaid).*

Why this design for concurrency:

- **Correctness lives in the database.** Read-then-write in the application is racy. The exclusion constraints guarantee no overlap no matter how many API replicas run, without table locks or `SERIALIZABLE`.
- **Bookings serialized per dealership, with the read inside the lock.** Each booking is one short transaction: `pg_advisory_xact_lock(dealership)`, check the idempotency key (a retry gets its original booking back even if that booking took the last free pair), read technicians and bays with their overlapping bookings, pick the first free qualified pair, insert, commit. Under `READ COMMITTED` each statement sees everything committed before it, and the previous lock holder committed before releasing the lock, so the read is never stale. Two bookings for the same dealership can therefore never pick the same pair: every free technician and bay is usable, and `409 no_capacity` means nothing is free. No retry loop is needed.
- **Cost of the lock.** Bookings at one dealership run one after another, each holding the lock for a few milliseconds (three indexed reads and one insert), against a real volume of tens of bookings per hour per dealership. In the test suite, a 25-request burst at one dealership completes in well under a second; a proper load test (k6) is listed as next. Availability reads take no lock at all.
- **Protecting the shared pool.** Waiting for a dealership's lock holds a database connection, so a burst at one dealership could take the whole pool (20 per process) and slow every other dealership. Each process therefore lets at most 4 bookings per dealership hold a connection; the rest wait in memory, without a connection, for up to 2 seconds. Bursts are still served in order (the 25-request burst test books all 10 free pairs), and a stuck dealership can never take more than 4 connections. If a booking waits more than 2 seconds for a writer slot, or 2 more for the dealership lock, or a statement runs past 5 seconds, the client gets `503 temporarily_unavailable` with `Retry-After` instead of queueing.
- **How this design was reached (two bugs found by tests, not in the first draft).** (1) The first version relied on the exclusion constraints, retrying up to 3 times on a clash. The real-Postgres concurrency test (25 parallel bookings for one slot) failed with `40P01 deadlock detected`: two inserts that clash on *both* constraints each wait for the other's uncommitted row. (2) The first fix added a per-dealership lock around the `INSERT` only, kept the read lock-free and kept the 3 retries. A burst test (25 requests, a dealership with 10 technicians and 10 bays) showed the flaw: every request picked the same first free pair, so after 3 lost races only 4 were booked and 21 were refused while 6 technicians and 6 bays were free. Moving the read inside the lock fixed it and removed the retries. The in-memory fake passed the race test and the burst test before each fix; only real PostgreSQL showed the bugs.
- **Safety net.** The exclusion constraints still guarantee no overlap even if a future code path forgets the lock. Through `Reserve`, a `23P01` on a technician or bay cannot happen (the read is under the lock), and neither can `40P01`: each transaction makes one insert under one dealership lock, so there is no lock cycle. Both are still mapped to a retryable `503`, never to `no_capacity`, so a future writer that breaks the rule fails safely. Composite foreign keys also guarantee that a booking's technician and bay belong to its dealership.

Availability (`GET .../availability`) uses the same `PickResources` function, so the "can I book?" answer and the "book it" logic cannot drift apart. Availability is advisory; the booking call is the source of truth.

## 7. Technology choices

| Choice | Why | Alternative considered |
|---|---|---|
| **Go 1.26** | Small static binary, fast cold start, strong concurrency, easy to read. It is my day-to-day language for microservices. | Java/Spring, Node.js. Heavier runtime or weaker typing for this kind of rule-heavy code. |
| **`net/http` std router** | Go 1.22+ supports method + path patterns; no framework needed for 15 routes. Fewer dependencies is less supply-chain risk. | chi, gin. Fine, but not needed. |
| **PostgreSQL 16** | `tstzrange` + `btree_gist` exclusion constraints solve double booking declaratively. Mature, managed options (RDS/Aurora). | MySQL (no exclusion constraints, would need locking), DynamoDB (conditional writes per time bucket, much more complex). |
| **pgx v5** | Actively maintained, native PostgreSQL types, exposes SQLSTATE codes and constraint names. | `database/sql` + lib/pq (maintenance mode). |
| **Embedded SQL migrations** | Schema versioned with code, no extra binary for reviewers. | golang-migrate, Atlas. Would use in production pipelines. |
| **`log/slog` JSON** | Structured logs in the standard library. | zap, zerolog. |
| **Prometheus client** | De-facto metrics standard; works with Grafana and AWS Managed Prometheus. | OpenTelemetry metrics (planned, see 8). |
| **Docker Compose** | One command to run API + DB for reviewers. | Local install of Postgres. |

## 8. Observability

| Signal | What | How |
|---|---|---|
| **Logs** | One structured JSON line per request: `request_id`, route pattern, method, status, `duration_ms`. A client that disconnects is logged with status 499 at info level, not as a server error. Service logs carry the same `request_id` via a context-aware `slog` handler. Booking decisions log `appointment_id`, technician and bay. No personal data (names, emails, VINs) in logs. | `slog` + middleware; `X-Request-ID` accepted or generated and echoed back. |
| **Metrics** | `http_requests_total{route,method,status}`, `http_request_duration_seconds{route}` (histogram), `bookings_total{outcome}` with outcomes `confirmed`, `no_capacity`, `vehicle_already_booked`, `unavailable`, `conflict`, `outside_opening_hours`, `rejected`, `idempotent_replay`, `not_found`, `error`; Go runtime and process metrics. Planned: pgx pool stats. | Prometheus `/metrics`. |
| **Tracing** | Design: OpenTelemetry spans for HTTP handler, booking use case and each SQL query, exported via OTLP to a collector (X-Ray / Tempo / Jaeger). Request ID becomes a span attribute so logs and traces join up. | Not implemented in the time box; middleware seam is in place. |
| **Health** | `/healthz` (process up), `/readyz` (DB reachable) for load balancer and ECS/Kubernetes probes. | |
| **Alerts (proposed)** | p95 booking latency > 300 ms for 5 min; 5xx rate > 1%; `no_capacity` ratio jump (business signal: dealership is overbooked); any `conflict` outcome (should be zero: a code path is bypassing the dealership lock); `unavailable` rate (lock contention or a stalled writer). | Grafana / CloudWatch alarms. |

## 9. Scalability, reliability, security

- **Stateless API**: scale horizontally behind a load balancer (ECS Fargate in my usual AWS setup). All coordination is in Postgres.
- **Indexes**: GiST indexes from the exclusion constraints also serve the overlap queries. B-tree on `(dealership_id)` for bays and technicians.
- **Partitioning path**: appointments are naturally partitioned by dealership and time. At large scale, partition `appointment` by month, or shard by dealership. The one rule that spans dealerships is `no_vehicle_overlap` (a car in two places); sharding by region would keep it within a region.
- **Read scaling**: availability is read-heavy. Could be served from a read replica or a short-TTL cache keyed by `(dealership, service_type, date)`, invalidated on book/cancel. Correctness is still enforced on write.
- **Reliability**: graceful shutdown drains in-flight requests. Timeouts at every layer: HTTP server read/write timeouts, an 8-second deadline per request, and PostgreSQL `statement_timeout` (5 s) and `lock_timeout` (2 s) on every connection. If a writer stalls while holding a dealership's lock, other bookings for that dealership give up after 2 to 4 seconds (writer slot, then lock) with `503 temporarily_unavailable` and `Retry-After`, instead of queueing forever, and the per-dealership writer limit keeps the pool free for other dealerships. The idempotency key on `POST /appointments` makes those client retries safe. Migrations run on start-up under a session advisory lock, on a dedicated connection without the request timeouts, so several replicas can start together even when a migration is slow; production would run them as a separate pipeline step.
- **Single points of failure**: the database. Production: Multi-AZ RDS/Aurora with automated backups and PITR.
- **Operations (production)**: `/metrics` moves to an internal port (it is on the API port here so a reviewer needs one container); migrations run as a pipeline step; demo data is never loaded (`SEED_DEMO_DATA` unset).
- **Security (production)**: OIDC/JWT at the gateway, dealership-scoped authorisation, TLS everywhere, secrets in AWS Secrets Manager, least-privilege IAM, parameterised queries only (no string-built SQL), SAST/SCA/secret scanning in CI. This repository's CI already runs staticcheck, `govulncheck` and a container build, with actions pinned to commit SHAs and tools and base images pinned to exact versions or digests. Customer data (names, emails, VINs) is personal data and is kept out of logs.

## 10. Extensions (not built)

Technician rosters and breaks; bay capabilities; customer-chosen technician; waitlist when `no_capacity`; suggest nearest alternative slots in the `409` body; events (`AppointmentConfirmed`) to an outbox for notifications and DMS sync; least-loaded technician allocation for fairness.

## 11. How GenAI was used in the design phase

I used Claude Code as a design and implementation agent. I made the decisions; the agent drafted, and I reviewed each draft before moving on. The decision log is in [`docs/ai-collaboration/LOG.md`](ai-collaboration/LOG.md).

1. **Scenario choice.** Out of the options, I picked the service booking challenge because it looks simple on the surface, but it hides a hard problem: many people competing for the same limited slot at the same time. If you get that wrong, it doesn't just show an error. A real customer shows up and nobody is ready for them. I wanted to solve that properly. I chose PostgreSQL over SQLite so the no-double-booking guarantee could live in the database.
2. **Ambiguities before design.** I had the agent list every unclear requirement with a proposed assumption, and reviewed them before any design was written. The agreed list is section 2.
3. **Comparing consistency options.** I asked for a comparison of four ways to prevent double booking: an application-level check (racy across replicas), `SELECT ... FOR UPDATE` on resource rows (works, but needs careful lock ordering), `SERIALIZABLE` isolation (works, but every contention becomes an opaque retry) and PostgreSQL exclusion constraints. I chose exclusion constraints because the guarantee holds across any number of replicas without lock ordering.
4. **Scope control.** Broader ideas (technician rosters, notifications, a UI) were cut to fit the time box and listed as extensions in section 10.
5. **Edge cases first.** Before coding, I asked the agent for edge cases (DST changes, back-to-back jobs, a race for the last slot); they became the first domain and concurrency tests. They did not reveal the deadlock or the vehicle double booking: real-database tests and a review did (section 6 and the log).
6. **Changing the design on evidence.** The first design relied on the exclusion constraints with up to 3 retries. A concurrency test against real PostgreSQL showed deadlocks, so I changed the write path to serialize inserts per dealership. Reviewing that fix, I questioned its trade-off (a lock-free read plus 3 retries): in a burst, requests could be refused while capacity was still free. A burst test confirmed it, and the read moved inside the lock (section 6).

What I did not delegate: the scenario and layer, the consistency model, the API shape and the trade-offs in section 7.
