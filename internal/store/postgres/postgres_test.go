package postgres_test

// Integration tests against a real PostgreSQL. They run when TEST_DATABASE_URL
// is set (see `make test-integration`) and are skipped otherwise, so `go test
// ./...` works on a laptop without Docker.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
	"github.com/hlaing-dev/keyloop-challenge/internal/store/postgres"
	seed "github.com/hlaing-dev/keyloop-challenge/internal/testfixture"
)

var (
	store *postgres.Store
	pool  *pgxpool.Pool
)

// TestMain prepares a fresh schema when TEST_DATABASE_URL is set. Without it,
// every test here is skipped (visibly, via requireDB), so `go test ./...`
// still works on a laptop without Docker.
func TestMain(m *testing.M) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		os.Exit(m.Run())
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		panic(err)
	}
	// The schema is dropped below: refuse anything that is not a test database.
	if !strings.HasSuffix(cfg.ConnConfig.Database, "_test") {
		panic(fmt.Sprintf("TEST_DATABASE_URL must name a database ending in _test, got %q", cfg.ConnConfig.Database))
	}
	postgres.Configure(cfg) // same lock and statement timeouts as production
	if pool, err = pgxpool.NewWithConfig(ctx, cfg); err != nil {
		panic(err)
	}
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		panic(err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		panic(err)
	}
	if err := postgres.SeedDemoData(ctx, pool); err != nil {
		panic(err)
	}
	store = postgres.New(pool)
	if err := seedVehicles(ctx, 40); err != nil {
		panic(err)
	}
	code := m.Run()
	pool.Close()
	os.Exit(code)
}

// requireDB skips the test when no database is configured.
func requireDB(t *testing.T) {
	t.Helper()
	if pool == nil {
		t.Skip("TEST_DATABASE_URL not set: skipping PostgreSQL integration test")
	}
}

func reset(t *testing.T) {
	t.Helper()
	requireDB(t)
	if _, err := pool.Exec(context.Background(), `TRUNCATE appointment`); err != nil {
		t.Fatal(err)
	}
}

// vehicles are extra cars owned by Jane, so tests can make many bookings at
// once without tripping the no_vehicle_overlap constraint.
var (
	vehicles    []uuid.UUID
	nextVehicle atomic.Int32
)

func seedVehicles(ctx context.Context, n int) error {
	for i := range n {
		id := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO vehicle (id, customer_id, vin, make, model) VALUES ($1, $2, $3, 'Test', 'Car')`,
			id, seed.CustomerJane, fmt.Sprintf("TESTVIN%010d", i))
		if err != nil {
			return err
		}
		vehicles = append(vehicles, id)
	}
	return nil
}

// freshVehicle returns a seeded vehicle not handed out before in this run.
func freshVehicle() uuid.UUID {
	return vehicles[int(nextVehicle.Add(1)-1)%len(vehicles)]
}

func mon(h, m int) time.Time { return time.Date(2026, 12, 7, h, m, 0, 0, time.UTC) }

func svc() *booking.Service {
	return booking.New(store, booking.WithClock(func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }))
}

func cmd(st uuid.UUID, start time.Time) booking.BookCommand {
	return booking.BookCommand{
		DealershipID: seed.Dealership, CustomerID: seed.CustomerJane, VehicleID: seed.VehicleJane,
		ServiceTypeID: st, Start: start,
	}
}

// appt builds a fixture appointment. Each one gets its own vehicle so that
// only the technician and bay constraints are exercised unless a test sets
// VehicleID itself.
func appt(tech, bay uuid.UUID, start, end time.Time) domain.Appointment {
	return domain.Appointment{
		ID: uuid.New(), DealershipID: seed.Dealership, CustomerID: seed.CustomerJane,
		VehicleID: freshVehicle(), ServiceTypeID: seed.OilChange,
		TechnicianID: tech, BayID: bay, Slot: domain.Interval{Start: start, End: end},
		Status: domain.StatusConfirmed, CreatedAt: time.Now().UTC(),
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	requireDB(t)
	if err := postgres.Migrate(context.Background(), pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

func TestSeedMatchesInMemoryFixture(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	if err := postgres.SeedDemoData(ctx, pool); err != nil {
		t.Fatalf("seeding twice must be harmless: %v", err)
	}
	d, err := store.GetDealership(ctx, seed.Dealership)
	if err != nil {
		t.Fatal(err)
	}
	if d.Location.String() != "Europe/London" || d.Opens != domain.NewClockTime(8, 0) || d.Closes != domain.NewClockTime(18, 0) {
		t.Errorf("dealership = %+v", d)
	}
	mem := seed.Memory()
	for _, id := range []uuid.UUID{seed.OilChange, seed.AnnualService, seed.EVBatteryCheck, seed.TyreChange} {
		got, err := store.GetServiceType(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := mem.GetServiceType(ctx, id)
		if got != want {
			t.Errorf("service type %s: db %+v, memory %+v", id, got, want)
		}
	}
	c, err := store.LoadCapacity(ctx, seed.Dealership, domain.Interval{Start: mon(0, 0), End: mon(23, 0)})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Technicians) != 3 || len(c.Bays) != 2 || c.Technicians[0].Name != "Alice" {
		t.Errorf("capacity = %+v", c)
	}
}

func TestExclusionConstraints(t *testing.T) {
	requireDB(t)
	ctx := context.Background()

	t.Run("same technician overlapping is rejected", func(t *testing.T) {
		reset(t)
		if err := store.InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))); err != nil {
			t.Fatal(err)
		}
		err := store.InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay2, mon(10, 30), mon(11, 30)))
		if !errors.Is(err, domain.ErrConflict) {
			t.Errorf("err = %v, want ErrConflict", err)
		}
	})

	t.Run("same bay overlapping is rejected", func(t *testing.T) {
		reset(t)
		if err := store.InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))); err != nil {
			t.Fatal(err)
		}
		err := store.InsertAppointment(ctx, appt(seed.TechBen, seed.Bay1, mon(10, 59), mon(11, 30)))
		if !errors.Is(err, domain.ErrConflict) {
			t.Errorf("err = %v, want ErrConflict", err)
		}
	})

	t.Run("same vehicle overlapping is rejected and not retryable", func(t *testing.T) {
		reset(t)
		first := appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))
		if err := store.InsertAppointment(ctx, first); err != nil {
			t.Fatal(err)
		}
		second := appt(seed.TechBen, seed.Bay2, mon(10, 30), mon(11, 30))
		second.VehicleID = first.VehicleID
		err := store.InsertAppointment(ctx, second)
		if !errors.Is(err, domain.ErrVehicleAlreadyBooked) || errors.Is(err, domain.ErrConflict) {
			t.Errorf("err = %v, want ErrVehicleAlreadyBooked only", err)
		}
	})

	t.Run("back to back is allowed", func(t *testing.T) {
		reset(t)
		if err := store.InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay1, mon(11, 0), mon(12, 0))); err != nil {
			t.Errorf("back-to-back insert failed: %v", err)
		}
	})

	t.Run("cancelled booking does not block", func(t *testing.T) {
		reset(t)
		a := appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))
		if err := store.InsertAppointment(ctx, a); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CancelAppointment(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))); err != nil {
			t.Errorf("insert over cancelled slot failed: %v", err)
		}
	})

	t.Run("duplicate idempotency key", func(t *testing.T) {
		reset(t)
		a := appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))
		a.IdempotencyKey = "k1"
		if err := store.InsertAppointment(ctx, a); err != nil {
			t.Fatal(err)
		}
		b := appt(seed.TechBen, seed.Bay2, mon(13, 0), mon(14, 0))
		b.IdempotencyKey = "k1"
		if err := store.InsertAppointment(ctx, b); !errors.Is(err, domain.ErrDuplicateIdempotency) {
			t.Errorf("err = %v, want ErrDuplicateIdempotency", err)
		}
	})
}

func TestBookAndReadBack(t *testing.T) {
	reset(t)
	ctx := context.Background()
	a, _, err := svc().Book(ctx, cmd(seed.OilChange, mon(10, 0)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAppointment(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TechnicianName != "Alice" || got.BayName != "Bay 1" || !got.Slot.Start.Equal(mon(10, 0)) || !got.Slot.End.Equal(mon(11, 0)) {
		t.Errorf("read back %+v", got)
	}
	if _, err := store.GetAppointment(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown id err = %v", err)
	}
}

func TestCancel(t *testing.T) {
	reset(t)
	ctx := context.Background()
	a, _, err := svc().Book(ctx, cmd(seed.OilChange, mon(10, 0)))
	if err != nil {
		t.Fatal(err)
	}
	c, err := store.CancelAppointment(ctx, a.ID)
	if err != nil || c.Status != domain.StatusCancelled || c.TechnicianName != "Alice" {
		t.Fatalf("cancel: %+v, %v", c, err)
	}
	if _, err := store.CancelAppointment(ctx, a.ID); !errors.Is(err, domain.ErrAlreadyCancelled) {
		t.Errorf("second cancel err = %v", err)
	}
	if _, err := store.CancelAppointment(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown cancel err = %v", err)
	}
}

// The key guarantee: many concurrent requests for the same slot, through the
// full service + real database, produce exactly as many bookings as there is
// capacity, and the database never holds an overlap.
func TestConcurrentBookingsNeverDoubleBook(t *testing.T) {
	reset(t)
	s := svc()
	const n = 25
	var ok atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		c := cmd(seed.OilChange, mon(10, 0))
		c.VehicleID = freshVehicle() // one car per request: only technicians and bays are contended
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := s.Book(context.Background(), c)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, domain.ErrNoCapacity):
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if ok.Load() != 2 {
		t.Errorf("confirmed = %d, want 2 (two general technicians, two bays)", ok.Load())
	}
	var overlaps int
	err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM appointment a JOIN appointment b
		  ON a.id < b.id AND a.status = 'confirmed' AND b.status = 'confirmed'
		 AND a.slot && b.slot
		 AND (a.technician_id = b.technician_id OR a.bay_id = b.bay_id OR a.vehicle_id = b.vehicle_id)`).Scan(&overlaps)
	if err != nil {
		t.Fatal(err)
	}
	if overlaps != 0 {
		t.Errorf("found %d overlapping bookings in the database", overlaps)
	}
}

// A larger dealership (10 general technicians, 10 bays) hit by a burst of 25
// requests for the same slot, one car each. Every free technician and bay must
// be used: exactly 10 bookings, and only the 15 that truly do not fit are told
// there is no capacity. Nobody may be refused while a pair is still free.
func TestBurstUsesEveryFreeTechnicianAndBay(t *testing.T) {
	reset(t)
	ctx := context.Background()
	const resources, n = 10, 25
	large := largeDealership(t, resources)

	s := svc()
	var ok, full atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		c := cmd(seed.OilChange, mon(10, 0))
		c.DealershipID, c.VehicleID = large, freshVehicle()
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := s.Book(ctx, c)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, domain.ErrNoCapacity):
				full.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if ok.Load() != resources || full.Load() != n-resources {
		t.Errorf("confirmed=%d no_capacity=%d, want %d and %d (free technicians and bays were left unused)",
			ok.Load(), full.Load(), resources, n-resources)
	}
}

// The same car requested many times at once for one slot: exactly one booking
// wins and every other request is told the vehicle is already booked, even
// though a technician and a bay are still free.
func TestConcurrentBookingsSameVehicle(t *testing.T) {
	reset(t)
	s := svc()
	const n = 10
	var ok, vehicleBusy atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := s.Book(context.Background(), cmd(seed.OilChange, mon(10, 0)))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, domain.ErrVehicleAlreadyBooked):
				vehicleBusy.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if ok.Load() != 1 || vehicleBusy.Load() != n-1 {
		t.Errorf("confirmed=%d vehicle_already_booked=%d, want 1 and %d", ok.Load(), vehicleBusy.Load(), n-1)
	}
}

func TestConcurrentIdempotentRequests(t *testing.T) {
	reset(t)
	s := svc()
	c := cmd(seed.OilChange, mon(10, 0))
	c.IdempotencyKey = "same-request"
	const n = 10
	ids := make(chan uuid.UUID, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, _, err := s.Book(context.Background(), c)
			if err != nil {
				t.Errorf("Book: %v", err)
				return
			}
			ids <- a.ID
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[uuid.UUID]bool{}
	for id := range ids {
		seen[id] = true
	}
	if len(seen) != 1 {
		t.Errorf("got %d distinct appointments for one idempotency key, want 1", len(seen))
	}
}

// A writer that stalls while holding the dealership lock must not block other
// bookings forever: they give up after LockTimeout with ErrUnavailable.
func TestStuckWriterTimesOutInsteadOfBlocking(t *testing.T) {
	reset(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, seed.Dealership); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = store.InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0)))
	elapsed := time.Since(start)

	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if elapsed < postgres.LockTimeout || elapsed > postgres.LockTimeout+2*time.Second {
		t.Errorf("gave up after %v, want about %v", elapsed, postgres.LockTimeout)
	}
}

// shortStatementStore returns a store whose statements time out after 100 ms
// and whose lock waits never time out, so a blocked query hits 57014
// (statement_timeout) rather than 55P03 (lock_timeout).
func shortStatementStore(t *testing.T) *postgres.Store {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "100"
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "0"
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return postgres.New(p)
}

// A statement timeout on the booking path is "busy, retry", not a 500.
func TestStatementTimeoutOnWriteIsUnavailable(t *testing.T) {
	reset(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, seed.Dealership); err != nil {
		t.Fatal(err)
	}
	err = shortStatementStore(t).InsertAppointment(ctx, appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0)))
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

// The same on a read: availability blocked behind a table lock times out as
// ErrUnavailable.
func TestStatementTimeoutOnReadIsUnavailable(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `LOCK TABLE technician IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	_, err = shortStatementStore(t).LoadCapacity(ctx, seed.Dealership, domain.Interval{Start: mon(8, 0), End: mon(18, 0)})
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

// largeDealership creates (once) a second dealership with `size` general
// technicians and `size` bays, all named so they sort after the demo staff.
func largeDealership(t *testing.T, size int) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	large := uuid.MustParse("d2000000-0000-0000-0000-000000000001")
	if _, err := pool.Exec(ctx, `INSERT INTO dealership (id, name, timezone, opens_at, closes_at)
		VALUES ($1, 'Large test dealership', 'Europe/London', '08:00', '18:00') ON CONFLICT DO NOTHING`, large); err != nil {
		t.Fatal(err)
	}
	for i := range size {
		if _, err := pool.Exec(ctx, `INSERT INTO technician (id, dealership_id, name, skills)
			VALUES ($1, $2, $3, '{general}') ON CONFLICT DO NOTHING`,
			largeTech(i), large, fmt.Sprintf("Tech %02d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO service_bay (id, dealership_id, name)
			VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			uuid.NewSHA1(large, []byte(fmt.Sprint("bay", i))), large, fmt.Sprintf("Bay %02d", i)); err != nil {
			t.Fatal(err)
		}
	}
	return large
}

func largeTech(i int) uuid.UUID {
	return uuid.NewSHA1(uuid.MustParse("d2000000-0000-0000-0000-000000000001"), []byte(fmt.Sprint("tech", i)))
}

// The idempotency guarantee when capacity runs out: only Alice does tyres, so
// exactly one tyre job fits at 10:00. Ten copies of the same request (same
// key) must all get that one booking back, never "no capacity".
func TestConcurrentIdempotentRequestsWhenOnlyOnePairIsFree(t *testing.T) {
	reset(t)
	s := svc()
	c := cmd(seed.TyreChange, mon(10, 0))
	c.IdempotencyKey = "tyres-once"
	const n = 10
	ids := make(chan uuid.UUID, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			a, _, err := s.Book(context.Background(), c)
			if err != nil {
				t.Errorf("Book: %v", err)
				return
			}
			ids <- a.ID
		}()
	}
	close(start)
	wg.Wait()
	close(ids)
	seen := map[uuid.UUID]bool{}
	for id := range ids {
		seen[id] = true
	}
	if len(seen) != 1 {
		t.Errorf("got %d distinct appointments, want 1", len(seen))
	}
}

// Idempotency keys are per customer: Jane and Tom may both send key "1".
func TestIdempotencyKeysAreScopedPerCustomer(t *testing.T) {
	reset(t)
	s := svc()
	jane := cmd(seed.OilChange, mon(10, 0))
	jane.IdempotencyKey = "1"
	tom := jane
	tom.CustomerID, tom.VehicleID = seed.CustomerTom, seed.VehicleTom
	a, _, err := s.Book(context.Background(), jane)
	if err != nil {
		t.Fatal(err)
	}
	b, replayed, err := s.Book(context.Background(), tom)
	if err != nil || replayed || a.ID == b.ID {
		t.Fatalf("tom: %+v replayed=%v err=%v, want a new booking", b, replayed, err)
	}
}

// A booking can only use a technician of its own dealership.
func TestTechnicianMustBelongToTheDealership(t *testing.T) {
	reset(t)
	largeDealership(t, 1)
	err := store.InsertAppointment(context.Background(), appt(largeTech(0), seed.Bay1, mon(10, 0), mon(11, 0)))
	if err == nil {
		t.Fatal("booking with another dealership's technician was accepted")
	}
}

// A stuck dealership can hold at most its writer limit of pool connections:
// further bookings there wait in memory and give up with ErrUnavailable,
// while another dealership books normally at the same time.
func TestWritersPerDealershipAreLimited(t *testing.T) {
	reset(t)
	ctx := context.Background()
	// The limited store gets its own pool, so its connections can be counted.
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	postgres.Configure(cfg)
	ownPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ownPool.Close()
	limited := postgres.New(ownPool, postgres.WithMaxWritersPerDealership(1))
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, seed.Dealership); err != nil {
		t.Fatal(err)
	}
	s := booking.New(limited, booking.WithClock(func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }))

	// First booking takes the only slot and waits on the database lock.
	first := make(chan error, 1)
	go func() { _, _, err := s.Book(ctx, cmd(seed.OilChange, mon(10, 0))); first <- err }()
	time.Sleep(200 * time.Millisecond)

	// Second booking at the same dealership waits in memory, then gives up.
	second := make(chan error, 1)
	go func() {
		c := cmd(seed.OilChange, mon(12, 0))
		c.CustomerID, c.VehicleID = seed.CustomerTom, seed.VehicleTom
		_, _, err := s.Book(ctx, c)
		second <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if got := ownPool.Stat().AcquiredConns(); got != 1 {
		t.Errorf("stuck dealership holds %d pool connections, want 1 (the second booking must wait without one)", got)
	}

	// Meanwhile another dealership is not affected.
	other := cmd(seed.OilChange, mon(10, 0))
	other.DealershipID, other.VehicleID = largeDealership(t, 1), freshVehicle()
	began := time.Now()
	if _, _, err := s.Book(ctx, other); err != nil || time.Since(began) > time.Second {
		t.Errorf("other dealership: err=%v after %v, want a quick booking", err, time.Since(began))
	}

	if err := <-second; !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("second booking at the stuck dealership: err=%v, want ErrUnavailable", err)
	}
	if err := <-first; !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("first booking behind the held lock: err=%v, want ErrUnavailable (lock timeout)", err)
	}
}

// Start-up must survive another replica migrating for longer than the request
// lock_timeout (2 s).
func TestMigrateWaitsForAnotherReplicaBeyondLockTimeout(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	other, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SELECT pg_advisory_lock($1)`, postgres.MigrationLockID); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(postgres.LockTimeout + 500*time.Millisecond)
		_, _ = other.Exec(ctx, `SELECT pg_advisory_unlock($1)`, postgres.MigrationLockID)
		other.Release()
	}()
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatalf("Migrate while another replica held the lock: %v", err)
	}
}

// A vehicle clash on the real database names the appointment that blocks it,
// and an appointment reads back exactly as the booking returned it (whole
// seconds, time zone and service name included).
func TestVehicleClashAndReadBackOnPostgres(t *testing.T) {
	reset(t)
	ctx := context.Background()
	// A clock with nanoseconds, like production: PostgreSQL keeps only
	// microseconds, so an unrounded created_at would read back differently.
	s := booking.New(store, booking.WithClock(func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 123456789, time.UTC) }))
	first, _, err := s.Book(ctx, cmd(seed.OilChange, mon(10, 0)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAppointment(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(first.CreatedAt) || got.DealershipTimeZone != "Europe/London" || got.ServiceTypeName != "Oil change" {
		t.Errorf("read back %+v, booked %+v", got, first)
	}

	_, _, err = s.Book(ctx, cmd(seed.OilChange, mon(10, 30)))
	var booked *domain.VehicleBookedError
	if !errors.As(err, &booked) || booked.AppointmentID != first.ID || !booked.Slot.Start.Equal(mon(10, 0)) {
		t.Errorf("err = %v, want VehicleBookedError naming %s", err, first.ID)
	}
}

func TestReferenceDataOnPostgres(t *testing.T) {
	requireDB(t)
	ctx := context.Background()
	ds, err := store.ListDealerships(ctx)
	if err != nil || len(ds) == 0 || ds[0].Opens.String() != "08:00" || ds[0].Location.String() != "Europe/London" {
		t.Fatalf("dealerships = %+v, %v", ds, err)
	}
	sts, err := store.ListServiceTypes(ctx)
	if err != nil || len(sts) != 4 || sts[0].Name != "Annual service" || sts[0].Duration != 2*time.Hour {
		t.Errorf("service types = %+v, %v", sts, err)
	}
	vs, err := store.ListVehicles(ctx, seed.CustomerTom)
	if err != nil || len(vs) != 1 || vs[0].Make != "Toyota" {
		t.Errorf("Tom's vehicles = %+v, %v", vs, err)
	}
	if _, err := store.GetCustomer(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown customer: err = %v", err)
	}
}

// The day schedule on the real database: the dealership's local day, start
// order, status filter, and nothing from the next day.
func TestDayScheduleOnPostgres(t *testing.T) {
	reset(t)
	ctx := context.Background()
	s := svc()
	late, _, err := s.Book(ctx, tomCmdPG(seed.OilChange, mon(11, 0)))
	if err != nil {
		t.Fatal(err)
	}
	early, _, err := s.Book(ctx, cmd(seed.OilChange, mon(9, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Book(ctx, cmd(seed.OilChange, mon(9, 0).AddDate(0, 0, 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cancel(ctx, late.ID); err != nil {
		t.Fatal(err)
	}

	day, err := s.DaySchedule(ctx, seed.Dealership, mon(0, 0), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(day.Appointments) != 2 || day.Appointments[0].ID != early.ID || day.Appointments[1].ID != late.ID ||
		day.Appointments[1].Status != domain.StatusCancelled || day.Appointments[0].ServiceTypeName != "Oil change" {
		t.Errorf("Monday = %+v", day.Appointments)
	}
	confirmed, err := s.DaySchedule(ctx, seed.Dealership, mon(0, 0), domain.StatusConfirmed)
	if err != nil || len(confirmed.Appointments) != 1 || confirmed.Appointments[0].ID != early.ID {
		t.Errorf("confirmed only = %+v, %v", confirmed.Appointments, err)
	}
	mine, _, err := s.CustomerAppointments(ctx, seed.CustomerJane, nil, 50)
	if err != nil || len(mine) != 2 || mine[0].ID != early.ID {
		t.Errorf("Jane's appointments = %+v, %v", mine, err)
	}
}

func tomCmdPG(st uuid.UUID, start time.Time) booking.BookCommand {
	c := cmd(st, start)
	c.CustomerID, c.VehicleID = seed.CustomerTom, seed.VehicleTom
	return c
}

// Cancel waiting on a locked row gives up after lock_timeout with
// ErrUnavailable (a 503 the client can retry), not a 500.
func TestCancelBlockedByARowLockIsUnavailable(t *testing.T) {
	reset(t)
	ctx := context.Background()
	a := appt(seed.TechAlice, seed.Bay1, mon(10, 0), mon(11, 0))
	if err := store.InsertAppointment(ctx, a); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT 1 FROM appointment WHERE id = $1 FOR UPDATE`, a.ID); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "100"
	short, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer short.Close()
	if _, err := postgres.New(short).CancelAppointment(ctx, a.ID); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestCustomerAppointmentsPagedOnPostgres(t *testing.T) {
	reset(t)
	ctx := context.Background()
	s := svc()
	var want []uuid.UUID
	for _, h := range []int{9, 11, 13} {
		a, _, err := s.Book(ctx, cmd(seed.TyreChange, mon(h, 0)))
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, a.ID)
	}
	first, next, err := s.CustomerAppointments(ctx, seed.CustomerJane, nil, 2)
	if err != nil || len(first) != 2 || next == nil || first[0].ID != want[0] || first[1].ID != want[1] {
		t.Fatalf("first page = %v, next %v, err %v", first, next, err)
	}
	second, next, err := s.CustomerAppointments(ctx, seed.CustomerJane, next, 2)
	if err != nil || len(second) != 1 || next != nil || second[0].ID != want[2] {
		t.Errorf("second page = %v, next %v, err %v", second, next, err)
	}
}
