# AI Collaboration Log

How I directed the AI agent (Claude Code) on this project and how I checked its work, in the order it happened. The first five commits were reorganised into logical layers after the initial build, which is why they share one timestamp; later commits follow the order of the work (the read endpoints' code and their docs were also committed as two commits a moment apart). This log, not the commit timestamps, records the order of events.

Format: **What I asked or decided** -> **What came back** -> **What I changed** -> **How I verified**.

---

## Scoping

- **Decision:** Scenario A (Unified Service Scheduler), backend layer, Go with PostgreSQL. It is closest to the Go services on PostgreSQL that I build day to day, and "a bay and a qualified technician must both be free for the whole job" is real business logic with a hard concurrency edge.
- **Decision:** PostgreSQL in Docker rather than SQLite, so the no-double-booking rule can be enforced by the database, not only by application code.

## Requirements and design

- **Asked:** list every ambiguous requirement with a proposed assumption, before any design.
- **Came back:** nine assumptions, A1 to A9: skills-based qualification, any bay fits any job, opening hours without rosters, half-open intervals, UTC storage with dealership time zones, the system chooses the resources, and others. A10 and A11 came later from review findings, A12 and A13 from my own passes over the HTTP layer and the cancel rules.
- **Decided:** I reviewed the list and kept it as section 2 of the design document.
- **Asked:** the design document: architecture, components, data flow, technology choices, observability. And a comparison of ways to prevent double booking: application check, `SELECT ... FOR UPDATE`, `SERIALIZABLE`, exclusion constraints.
- **Decided:** exclusion constraints with bounded optimistic retries (later replaced by reading inside a per-dealership lock, see below); idempotency keys on booking; a cancel endpoint so capacity can be released. Rosters, notifications and a UI stay out of scope.
- **Gate:** I approved the design before any code was written.

## Build order

- **Direction:** pure domain rules first (no database), then the booking service against an in-memory store, then the PostgreSQL store, then the HTTP layer. Each layer has its own tests before moving up.
- **Why:** the overlap and allocation rules are the core business logic; keeping them pure makes the tests fast and exact.

## Bug found by the real-database test (most important entry)

- **What happened:** all in-memory tests passed, including a 20-goroutine race test. The same race against real PostgreSQL (25 parallel bookings for one slot) failed: one booking confirmed instead of two, and the rest returned `ERROR: deadlock detected (SQLSTATE 40P01)`.
- **Evidence:** the failing run, excerpted (24 identical deadlock lines shortened to one; the module was later renamed):
  ```
  postgres_test.go:242: unexpected error: ERROR: deadlock detected (SQLSTATE 40P01)
  postgres_test.go:250: confirmed = 1, want 2 (two general technicians, two bays)
  FAIL  .../internal/store/postgres  24.756s
  ```
- **Root cause:** two concurrent inserts that clash on *both* exclusion constraints (same technician and same bay) each wait for the other's uncommitted row, so PostgreSQL aborts one as a deadlock. The in-memory store uses one mutex, so it could never show this.
- **Options weighed:** (a) treat 40P01 as a retryable conflict only: works, but wastes retries under contention so capacity can go unused; (b) `SERIALIZABLE`: same problem, opaque retries; (c) serialize only the INSERT per dealership with `pg_advisory_xact_lock`, keep reads lock-free. Chose (c), plus (a) as defence in depth. (Revised later: the lock-free read let requests be refused while capacity was free, see "Questioning a trade-off".)
- **Verified:** concurrency tests run 10 times in a row with `-race`, all green; a SQL self-join in the test asserts zero overlapping confirmed rows.
- **Lesson:** an in-memory fake can be faithful to the rules and still not faithful to the database's locking. Concurrency claims need tests against the real engine.

## Mutation testing the domain rules

- **Asked:** break each business rule on purpose and confirm a test fails.
- **Result:** 4 of 5 mutations were caught (closed intervals, ignoring skill, ignoring the bay, ignoring closing time). **Ignoring the dealership time zone was not caught**: in London the UTC date and local date always match during opening hours, so no test could tell.
- **Fix:** added a Los Angeles (UTC-8) case where 17:00 local on 7 Dec is 01:00 UTC on 8 Dec. The mutation is now caught.

## Smaller corrections during the build

- Go's HTTP client refuses header values with newlines, so the "unsafe request ID" test now uses `bad id <script>`.
- The access log printed `request_id` twice and the duration in nanoseconds. Fixed to one `request_id` and `duration_ms`. Found by reading the real container logs, not by a test.
- The demo script's step order freed the wrong bay on cancel, which made the output confusing. Re-ordered and re-ran against Docker.
- Port 8080 was taken on my machine, so the API host port is configurable (`API_PORT`).
- `make cover` failed with the auto-downloaded Go toolchain for packages without tests; coverage now runs on the packages that have tests.
- Mermaid diagrams did not render in every Markdown viewer, so they are also rendered to PNG in `docs/diagrams/` (sources kept as `.mmd`).

## Independent review against the brief

- **Asked:** a separate AI session, with no memory of how the code was written, to review the repository against every requirement and evaluation criterion in the brief and list must-fix problems, without changing code. The same idea as a second engineer reviewing a pull request with fresh eyes.
- **Most important finding:** one vehicle could be booked into two overlapping appointments (for example in Bay 1 and Bay 2 at the same time). The technician and bay rules did not cover the car itself.
- **Fix:** a third exclusion constraint, `no_vehicle_overlap` (migration 003), mapped to a non-retryable `409 vehicle_already_booked`, since picking another technician or bay cannot help. The in-memory store mirrors the rule.
- **Verified:** new tests at service, HTTP and PostgreSQL level, including a concurrent same-vehicle race; the existing races now give each request its own car so they still exercise technicians and bays. Full suite against PostgreSQL, race tests repeated 10 times, and the demo script re-run on a fresh Docker stack.

- **Second finding:** the design document claimed "DB pool with timeouts", but none were set, so a writer stalled while holding a dealership's advisory lock would block every booking there.
- **Fix:** PostgreSQL `lock_timeout` (2 s) and `statement_timeout` (5 s) on every connection, an 8-second deadline per request, and `503 dealership_busy` (later renamed `temporarily_unavailable`) with `Retry-After` (not retried by the service, to avoid piling up on the lock). The design document now states exactly this.
- **Verified:** a PostgreSQL test holds the dealership lock in another transaction and asserts the booking gives up after about 2 seconds with the right error; breaking the error mapping on purpose makes it fail.

## Questioning a trade-off: refused while capacity was free

- **What I noticed:** reading the booking code, the fix for the deadlock locked only the INSERT. Capacity was still read without the lock, every request picked the *first* free technician and bay, and a lost race was retried at most 3 times before answering `409 no_capacity`. In a burst for one slot, every request picks the same pair, so after 3 lost races customers would be refused while other technicians and bays were still free. I judged that trade-off not worth it: the lock was already paid for on every booking, so keeping the read outside it saved almost nothing.
- **Asked:** write the failing test first, then fix. Test: a dealership with 10 general technicians and 10 bays, 25 concurrent requests for one slot, one car each; expect exactly 10 confirmed and 15 `no_capacity`.
- **Evidence before the fix** (real PostgreSQL, failed on 5 of 5 runs):
  ```
  postgres_test.go:371: confirmed=4 no_capacity=21, want 10 and 15 (free technicians and bays were left unused)
  FAIL  .../internal/store/postgres
  ```
  The same test against the in-memory store **passed** before the fix: its insert is too fast for requests to interleave. Second time the fake hid a concurrency problem.
- **Fix:** the store's new `Reserve` runs one transaction per booking: dealership advisory lock, read capacity, pick, insert, commit. Nothing else can book at that dealership in between, so the read is never stale. The retry loop is gone. A constraint conflict, which the lock now makes impossible for same-dealership bookings, is reported as `503` with `Retry-After`, never as `no_capacity`, since capacity may still be free.
- **Cost accepted:** bookings at one dealership run one after another, each holding the lock for a few milliseconds. Different dealerships do not wait for each other, and availability reads stay lock-free.
- **Verified:** the burst test now confirms exactly 10; full suite against PostgreSQL with `-race`; all concurrency tests repeated 10 times; demo script re-run on a fresh Docker stack. Mutation check: moving the capacity read back outside the lock makes the burst test fail again. Design document, sequence diagram, API contract and README updated to match.

## Independent code review, then fixes

- **Why:** reading `server.go` myself, I saw one file doing five jobs (routes, DTOs, validation, handlers, error mapping), and several known gaps that had been documented instead of fixed. The earlier review had graded against the brief, not judged the code as a senior Go reviewer would.
- **First, my own pass:** split `httpapi` by job (`server.go`, `dto.go` with self-validating request types, `handlers.go`, `errors.go`, `middleware.go`, `metrics.go`, `logging.go`); handlers depend on a small `BookingService` interface; JSON 404/405 for unknown routes and methods; statement timeouts (`57014`) become `503` on reads and writes; start times must be whole minutes; panic recovery no longer writes a second response; encoding errors are logged; dead code removed.
- **Then asked:** a fresh agent, given only the code (not this log, not my reasoning), to review it as a strict senior Go reviewer: correctness first, then design, idioms, tests, security and operations, and docs that contradict the code. Read-only.
- **Most important finding:** an idempotency race. The key was checked only before the dealership lock, so if two copies of one request raced for the last free pair, the second was told `409 no_capacity` although its own booking had succeeded. Our test missed it because the demo dealership has two free pairs. **Fix:** check the key again inside the lock; a new test with only one free technician sends ten copies at once and expects one appointment. Removing the check makes it fail.
- **Other findings fixed, each with a test that fails without the fix:**
  - Migrations ran under the request timeouts (2 s lock, 5 s statement), so a replica waiting for another replica's migration would crash at start-up. They now run on a dedicated connection without those timeouts.
  - One busy dealership could hold all 20 pooled connections while waiting for its lock, slowing every other dealership. Now at most 4 bookings per dealership hold a connection; the rest wait in memory for up to 2 s. A first version rejected the extras immediately, which made the burst test refuse customers again, so I changed it to wait.
  - Idempotency keys were global; now unique per customer (migration 004).
  - Demo data was a migration, so production would get a fake dealership. It now loads only with `SEED_DEMO_DATA=true`.
  - A booking's technician and bay are now guaranteed to belong to its dealership (composite foreign keys).
  - A client that disconnects is logged as 499, not counted as a 500.
  - CI: actions pinned to commit SHAs, `govulncheck` and staticcheck to exact versions, base images to digests, plus a container build.
  - Test-only code moved out of production packages; the PostgreSQL tests refuse a database whose name does not end in `_test`, and show as skipped without one; added a spring-forward DST test.
- **My own comments were wrong:** two of my code comments claimed a cross-dealership deadlock on one vehicle could happen. It cannot: each transaction makes one insert under one lock, so there is no lock cycle. I corrected the comments and the design document.
- **Where I disagreed:** it suggested dropping `appointment_vehicle_idx` as redundant. I kept it: the GiST index only covers confirmed rows, and the foreign key check needs all rows.
- **Verified:** full suite against PostgreSQL with `-race`, concurrency tests repeated 10 times, staticcheck and govulncheck clean, demo script and the live race re-run on a fresh Docker stack. Coverage at that point: 89.7% of statements in `internal/...`, including PostgreSQL.

## API responses: RFC 9457 problem details and one representation

- **What I noticed:** watching the demo output, the error responses looked home-made (`{"error":{"code","message"}}`), the same booking returned `created_at` with nanoseconds when created and microseconds when read, and a client needed extra calls to show a booking (no service name, no time zone).
- **Decided:** keep success responses as the bare resource (as Stripe, GitHub and Google do) and move errors to the public standard, RFC 9457 Problem Details, done properly: `type` links to real documentation (`docs/errors.md`), `detail` describes this occurrence, a stable `code`, the `request_id`, and JSON Pointers for validation errors. One representation of an appointment for create, read and cancel.
- **Fix:** typed domain errors carry the specifics (which entity is missing, which slot is full, which appointment blocks the vehicle); `created_at` is rounded to whole seconds before it is stored; the demo script now prints real HTTP exchanges instead of trimmed fields.
- **Verified:** a test compares the booking response and a later read byte for byte; a real-PostgreSQL test with a nanosecond clock fails if the rounding is removed (the first version of that test used a clock at exactly midnight and could not catch it, so I changed it); a test fails if any error code lacks a section in `docs/errors.md`.

## From a booking engine to a usable scheduler

- **What I noticed:** trying the API as a client, I could not find a dealership ID without reading the seed data, and a service desk could not see its day. The booking engine was strong, but the brief asks to replace manual booking systems, and that needs a way in and a way to see the diary.
- **Decided:** five read-only endpoints: dealerships, service types, a customer's vehicles, the dealership's day schedule and the customer's appointments. No create or update for master data (it belongs to the CRM or DMS, assumption A7), no half-built authentication, and no pagination for a single dealership's day (tens of bookings).
- **Design points:** the day is the dealership's own calendar day (local midnight to midnight, 23 or 25 hours on clock-change days), not the UTC day; lists are wrapped in named fields; the schedule query is served by a new GiST index on `(dealership_id, slot)`; the `WHERE` clause is built only from fixed fragments with numbered parameters.
- **Verified:** tests at service, HTTP and real-PostgreSQL level. A Los Angeles test books 17:00 on Monday (01:00 Tuesday in UTC) and expects it on Monday's schedule only; switching the code to the UTC day makes it fail. The demo now discovers every ID through the API and ends with the day schedule.
- **Then:** testing the contract in an external Swagger page failed (wrong port, and the browser blocked the cross-origin call). Rather than open CORS to every site, the API now serves its own `/docs` (Swagger UI pinned with integrity hashes, strict Content-Security-Policy) and `/openapi.yaml`, so "Try it out" works on any port. A test fails if a route is missing from the contract; removing one path from the spec made it fail.
- **Then, again:** the editor's own Swagger preview (on another local port) still failed: the first server was `/`, which there means the preview itself, and the browser blocked the cross-origin call. Fix: the first server is `http://localhost:{port}` (so a tool can point at any port; `/docs` fills in its own), and CORS is allowed only for configured origins (`CORS_ALLOWED_ORIGINS`; docker-compose lists localhost only; never `*`). Checked in a browser from another origin, including a POST with its preflight. A test runs the page's port-rewrite regex against the real contract: my first version had a double backslash that would never have matched, and the test fails on it.
- **How the changes were delivered:** each on its own feature branch; after CI passed on the branch, `main` was fast-forwarded to it (no pull request was opened).

## Final reviews before submission

- **Asked:** two fresh sessions, given only the committed repository (and the brief), reviewed it independently: one as a staff-level Go reviewer, one as a hiring panel scoring the brief's four criteria. A third checked the video script against the brief and the repository.
- **Verdicts:** "reads as senior backend work… no must-fix bugs" and "invite to the final interview". Both pointed at the edges, not the core.
- **Found and fixed, each with a test:**
  - A non-ASCII `Idempotency-Key` reached PostgreSQL and became a 500; keys are now 1 to 128 visible ASCII characters (400 otherwise).
  - A cancel blocked by a row lock or a deadlock became a 500; it is now a retryable 503, like every other write.
  - An appointment that had already started could be cancelled; that is now `422 appointment_started` (assumption A13).
  - A service no technician at the dealership can do was `409 no_capacity` ("try later"); it is now `422 service_not_offered`.
  - A customer's appointment list had no limit; it is now paged with an opaque cursor on (start, id), served by an index (migration 006).
  - Request bodies: wrong content type is 415 (this also stops a page on another site sending a booking as `text/plain` without a CORS preflight), over 16 KB is 413, data after the JSON object is 400.
  - A panic after the response had started returned a truncated 200; the connection is now aborted.
  - `/docs` only rewrote the port, so it failed when opened as `127.0.0.1`; it now points at its own origin. The page's Content-Security-Policy is limited to the pinned Swagger UI folder, and CORS responses always vary by origin.
  - The demo script checked no statuses; it now fails on any unexpected status, can run on any Monday (`DATE=`), and CI runs it on the Docker stack. Running it on another Monday exposed a fixed idempotency key in the script itself, now derived from the date.
  - **My own log was wrong:** it said the last changes were merged through a pull request. They were not; `main` was fast-forwarded after CI passed on each branch. Corrected above. It also miscounted the commits that share one timestamp (five, not six).
- **Where I disagreed:** the Go reviewer suggested moving `/metrics` to a separate port. Right for production (section 9 of the design says so), not worth the extra moving part for a reviewer running one container. The panel called my agent-setup paragraph unverifiable; I kept the point and made it concrete (which sessions did what).

## End-to-end verification

- `docker compose up --build`, then `scripts/smoke.sh` against the container. The walkthrough now checks every step's status itself and exits with an error on a mismatch, and CI runs it on every push. Coverage with PostgreSQL: 91.1% of statements in `internal/...`.
