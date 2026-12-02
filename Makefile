TEST_DB_URL ?= postgres://scheduler:scheduler@localhost:5433/scheduler_test?sslmode=disable

.PHONY: run test test-integration cover lint db-up stop smoke race

## run: start Postgres + API in Docker (http://localhost:8080)
run:
	docker compose up --build -d --wait
	@echo "API on http://localhost:$${API_PORT:-8080}  (logs: docker compose logs -f api)"

## test: unit tests (domain, service, HTTP). No Docker needed.
test:
	./scripts/test-report.sh

## db-up: start only Postgres and create the test database (ignore "already exists")
db-up:
	docker compose up -d --wait db
	-docker compose exec -T db psql -U scheduler -c "CREATE DATABASE scheduler_test" 2>/dev/null

## test-integration: everything, including real-Postgres tests (concurrency, constraints)
test-integration: db-up
	TEST_DATABASE_URL="$(TEST_DB_URL)" ./scripts/test-report.sh

## cover: coverage across all packages, with Postgres
cover: db-up
	TEST_DATABASE_URL="$(TEST_DB_URL)" go test -count=1 -coverpkg=./internal/... -coverprofile=coverage.out \
		./internal/domain ./internal/booking ./internal/httpapi ./internal/store/postgres
	go tool cover -func=coverage.out | tail -1

## lint: go vet + gofmt check
lint:
	go vet ./...
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)

## smoke: run the cURL walkthrough against a running API
smoke:
	./scripts/smoke.sh

## race: 20 identical bookings at the same moment against a running API; exactly one wins
race:
	./scripts/race.sh

## stop: stop containers (keeps the data volume)
stop:
	docker compose stop
