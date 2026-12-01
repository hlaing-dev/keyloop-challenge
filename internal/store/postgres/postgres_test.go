package postgres_test

// Integration tests against a real PostgreSQL. They run when TEST_DATABASE_URL
// is set (see `make test-integration`) and are skipped otherwise, so `go test
// ./...` works on a laptop without Docker.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
	"github.com/hlaing-dev/keyloop-challenge/internal/seed"
	"github.com/hlaing-dev/keyloop-challenge/internal/store/postgres"
)

var (
	store *postgres.Store
	pool  *pgxpool.Pool
)

func TestMain(m *testing.M) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		// Run nothing, report success: unit tests cover logic without a DB.
		println("TEST_DATABASE_URL not set: skipping PostgreSQL integration tests")
		os.Exit(0)
	}
	ctx := context.Background()
	var err error
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		panic(err)
	}
	postgres.Configure(cfg) // same lock and statement timeouts as production
	if pool, err = pgxpool.NewWithConfig(ctx, cfg); err != nil {
		panic(err)
	}
	// Fresh schema for every run.
	if _, err := pool.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		panic(err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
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

func reset(t *testing.T) {
	t.Helper()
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
	if err := postgres.Migrate(context.Background(), pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

func TestSeedMatchesInMemoryFixture(t *testing.T) {
	ctx := context.Background()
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
	large := uuid.MustParse("d2000000-0000-0000-0000-000000000001")
	if _, err := pool.Exec(ctx, `INSERT INTO dealership (id, name, timezone, opens_at, closes_at)
		VALUES ($1, 'Large test dealership', 'Europe/London', '08:00', '18:00') ON CONFLICT DO NOTHING`, large); err != nil {
		t.Fatal(err)
	}
	for i := range resources {
		if _, err := pool.Exec(ctx, `INSERT INTO technician (id, dealership_id, name, skills)
			VALUES ($1, $2, $3, '{general}') ON CONFLICT DO NOTHING`,
			uuid.NewSHA1(large, []byte(fmt.Sprint("tech", i))), large, fmt.Sprintf("Tech %02d", i)); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO service_bay (id, dealership_id, name)
			VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			uuid.NewSHA1(large, []byte(fmt.Sprint("bay", i))), large, fmt.Sprintf("Bay %02d", i)); err != nil {
			t.Fatal(err)
		}
	}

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
