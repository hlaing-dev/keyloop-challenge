# AI Collaboration Log

How I directed the AI agent (Claude Code) on this project and how I checked its work, in the order it happened. The work was done in one intensive session; the git commits were organised into logical layers afterwards, so this log, not the commit timestamps, records the order of events.

Format: **What I asked or decided** -> **What came back** -> **What I changed** -> **How I verified**.

---

## Scoping

- **Decision:** Scenario A (Unified Service Scheduler), backend layer, Go with PostgreSQL. It is closest to the Go services on PostgreSQL that I build day to day, and "a bay and a qualified technician must both be free for the whole job" is real business logic with a hard concurrency edge.
- **Decision:** PostgreSQL in Docker rather than SQLite, so the no-double-booking rule can be enforced by the database, not only by application code.

## Requirements and design

- **Asked:** list every ambiguous requirement with a proposed assumption, before any design.
- **Came back:** nine assumptions (skills-based qualification, any bay fits any job, opening hours without rosters, half-open intervals, UTC storage with dealership time zones, system chooses the resources, and others).
- **Decided:** I reviewed the list and kept it as section 2 of the design document.
- **Asked:** the design document: architecture, components, data flow, technology choices, observability. And a comparison of ways to prevent double booking: application check, `SELECT ... FOR UPDATE`, `SERIALIZABLE`, exclusion constraints.
- **Decided:** exclusion constraints with bounded optimistic retries; idempotency keys on booking; a cancel endpoint so capacity can be released. Rosters, notifications and a UI stay out of scope.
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
- **Options weighed:** (a) treat 40P01 as a retryable conflict only: works, but wastes retries under contention so capacity can go unused; (b) `SERIALIZABLE`: same problem, opaque retries; (c) serialize only the INSERT per dealership with `pg_advisory_xact_lock`, keep reads lock-free. Chose (c), plus (a) as defence in depth.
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

- **Asked:** a separate AI session, prompted as Keyloop's strictest reviewer, to grade the repository against the brief's four evaluation criteria and list must-fix problems, without changing code.
- **Most important finding:** one vehicle could be booked into two overlapping appointments (for example in Bay 1 and Bay 2 at the same time). The technician and bay rules did not cover the car itself.
- **Fix:** a third exclusion constraint, `no_vehicle_overlap` (migration 003), mapped to a non-retryable `409 vehicle_already_booked`, since picking another technician or bay cannot help. The in-memory store mirrors the rule.
- **Verified:** new tests at service, HTTP and PostgreSQL level, including a concurrent same-vehicle race; the existing races now give each request its own car so they still exercise technicians and bays. Full suite against PostgreSQL, race tests repeated 10 times, and the demo script re-run on a fresh Docker stack.

- **Second finding:** the design document claimed "DB pool with timeouts", but none were set, so a writer stalled while holding a dealership's advisory lock would block every booking there.
- **Fix:** PostgreSQL `lock_timeout` (2 s) and `statement_timeout` (5 s) on every connection, an 8-second deadline per request, and `503 dealership_busy` with `Retry-After` (not retried by the service, to avoid piling up on the lock). The design document now states exactly this.
- **Verified:** a PostgreSQL test holds the dealership lock in another transaction and asserts the booking gives up after about 2 seconds with the right error; breaking the error mapping on purpose makes it fail.

## End-to-end verification

- `docker compose up --build`, then `scripts/smoke.sh` against the container: every step returned the expected status and allocation. Coverage with PostgreSQL: about 88% of statements in `internal/...`.
