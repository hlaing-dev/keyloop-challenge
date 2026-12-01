package booking_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
	"github.com/hlaing-dev/keyloop-challenge/internal/store/memory"
	seed "github.com/hlaing-dev/keyloop-challenge/internal/testfixture"
)

// Monday 7 Dec 2026. London is on GMT, so local time == UTC.
func mon(h, m int) time.Time { return time.Date(2026, 12, 7, h, m, 0, 0, time.UTC) }

var fixedNow = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

type countingMetrics struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *countingMetrics) BookingOutcome(o string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[o]++
}

func (c *countingMetrics) get(o string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[o]
}

func newService(t *testing.T, store booking.Store) (*booking.Service, *countingMetrics) {
	t.Helper()
	m := &countingMetrics{}
	return booking.New(store, booking.WithClock(func() time.Time { return fixedNow }), booking.WithMetrics(m)), m
}

func cmd(serviceType uuid.UUID, start time.Time) booking.BookCommand {
	return booking.BookCommand{
		DealershipID:  seed.Dealership,
		CustomerID:    seed.CustomerJane,
		VehicleID:     seed.VehicleJane,
		ServiceTypeID: serviceType,
		Start:         start,
	}
}

// tomCmd is cmd for Tom and his car, so it never clashes with Jane's car.
func tomCmd(serviceType uuid.UUID, start time.Time) booking.BookCommand {
	c := cmd(serviceType, start)
	c.CustomerID, c.VehicleID = seed.CustomerTom, seed.VehicleTom
	return c
}

// withOwnVehicle registers a fresh vehicle for Jane and returns cmd for it,
// for tests that need many bookings at once without a vehicle clash.
func withOwnVehicle(store *memory.Store, serviceType uuid.UUID, start time.Time) booking.BookCommand {
	c := cmd(serviceType, start)
	c.VehicleID = uuid.New()
	store.AddVehicle(domain.Vehicle{ID: c.VehicleID, CustomerID: seed.CustomerJane, VIN: "TEST", Make: "Test", Model: "Car"})
	return c
}

func mustBook(t *testing.T, svc *booking.Service, c booking.BookCommand) domain.Appointment {
	t.Helper()
	a, _, err := svc.Book(context.Background(), c)
	if err != nil {
		t.Fatalf("Book: %v", err)
	}
	return a
}

func TestBook_AllocatesQualifiedTechnicianAndBay(t *testing.T) {
	svc, _ := newService(t, seed.Memory())

	a := mustBook(t, svc, cmd(seed.OilChange, mon(10, 0)))

	if a.TechnicianID != seed.TechAlice || a.BayID != seed.Bay1 {
		t.Errorf("got %s/%s, want Alice/Bay 1", a.TechnicianName, a.BayName)
	}
	if a.Status != domain.StatusConfirmed {
		t.Errorf("status = %q", a.Status)
	}
	if !a.Slot.End.Equal(mon(11, 0)) {
		t.Errorf("end = %v, want 11:00 (60 min oil change)", a.Slot.End)
	}
}

func TestBook_SecondRequestGetsNextFreeResources(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	mustBook(t, svc, cmd(seed.OilChange, mon(10, 0)))

	b := mustBook(t, svc, tomCmd(seed.OilChange, mon(10, 30)))

	if b.TechnicianID != seed.TechBen || b.BayID != seed.Bay2 {
		t.Errorf("got %s/%s, want Ben/Bay 2", b.TechnicianName, b.BayName)
	}
}

func TestBook_BayIsTheBottleneck(t *testing.T) {
	store := seed.Memory()
	svc, _ := newService(t, store)
	mustBook(t, svc, cmd(seed.OilChange, mon(10, 0)))    // Alice, Bay 1
	mustBook(t, svc, tomCmd(seed.OilChange, mon(10, 0))) // Ben, Bay 2

	// Chloe (ev) is free, but both bays are taken.
	_, _, err := svc.Book(context.Background(), withOwnVehicle(store, seed.EVBatteryCheck, mon(10, 30)))
	if !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity", err)
	}
}

func TestBook_TechnicianIsTheBottleneck(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	mustBook(t, svc, cmd(seed.TyreChange, mon(10, 0))) // only Alice has tyres

	// Bay 2 is free, but no other tyre-qualified technician exists.
	_, _, err := svc.Book(context.Background(), tomCmd(seed.TyreChange, mon(10, 15)))
	if !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("err = %v, want ErrNoCapacity", err)
	}
}

func TestBook_BackToBackReusesSameResources(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	mustBook(t, svc, cmd(seed.OilChange, mon(10, 0)))

	b := mustBook(t, svc, cmd(seed.OilChange, mon(11, 0)))

	if b.TechnicianID != seed.TechAlice || b.BayID != seed.Bay1 {
		t.Errorf("got %s/%s, want Alice/Bay 1 again (half-open intervals)", b.TechnicianName, b.BayName)
	}
}

func TestBook_SameVehicleCannotOverlap(t *testing.T) {
	svc, m := newService(t, seed.Memory())
	mustBook(t, svc, cmd(seed.OilChange, mon(10, 0))) // Jane's car, Alice, Bay 1

	// Ben and Bay 2 are free, but Jane's car is already in Bay 1 until 11:00.
	_, _, err := svc.Book(context.Background(), cmd(seed.OilChange, mon(10, 30)))
	if !errors.Is(err, domain.ErrVehicleAlreadyBooked) {
		t.Fatalf("err = %v, want ErrVehicleAlreadyBooked", err)
	}
	if got := m.get("vehicle_already_booked"); got != 1 {
		t.Errorf("vehicle_already_booked = %d, want 1", got)
	}
	if got := m.get("conflict"); got != 0 {
		t.Errorf("conflict = %d, want 0 (a vehicle clash is its own error)", got)
	}
	// Back to back with the same car is fine (half-open intervals).
	mustBook(t, svc, cmd(seed.OilChange, mon(11, 0)))
}

func TestBook_CancelFreesVehicle(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	a := mustBook(t, svc, cmd(seed.OilChange, mon(10, 0)))
	if _, err := svc.Cancel(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	mustBook(t, svc, cmd(seed.OilChange, mon(10, 30)))
}

func TestBook_ValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		mod  func(*booking.BookCommand)
		want error
	}{
		{"runs past closing", func(c *booking.BookCommand) { c.ServiceTypeID = seed.AnnualService; c.Start = mon(16, 30) }, domain.ErrOutsideOpeningHours},
		{"before opening", func(c *booking.BookCommand) { c.Start = mon(7, 30) }, domain.ErrOutsideOpeningHours},
		{"in the past", func(c *booking.BookCommand) { c.Start = fixedNow.Add(-time.Hour) }, domain.ErrStartInPast},
		{"vehicle of another customer", func(c *booking.BookCommand) { c.VehicleID = seed.VehicleTom }, domain.ErrVehicleNotOwned},
		{"unknown dealership", func(c *booking.BookCommand) { c.DealershipID = uuid.New() }, domain.ErrNotFound},
		{"unknown service type", func(c *booking.BookCommand) { c.ServiceTypeID = uuid.New() }, domain.ErrNotFound},
		{"unknown vehicle", func(c *booking.BookCommand) { c.VehicleID = uuid.New() }, domain.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, _ := newService(t, seed.Memory())
			c := cmd(seed.OilChange, mon(10, 0))
			tt.mod(&c)
			if _, _, err := svc.Book(context.Background(), c); !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestCancel_FreesCapacity(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	a := mustBook(t, svc, cmd(seed.TyreChange, mon(10, 0)))

	if _, err := svc.Cancel(context.Background(), a.ID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if _, err := svc.Cancel(context.Background(), a.ID); !errors.Is(err, domain.ErrAlreadyCancelled) {
		t.Errorf("second cancel err = %v, want ErrAlreadyCancelled", err)
	}
	// Alice is free again.
	mustBook(t, svc, cmd(seed.TyreChange, mon(10, 0)))
}

// Allocation reads capacity inside the store's lock, so a booking committed
// just before always moves the next request on to the next free pair.
func TestBook_AllocationSeesPreviousBooking(t *testing.T) {
	store := seed.Memory()
	svc, _ := newService(t, store)
	mustBook(t, svc, cmd(seed.OilChange, mon(10, 0)))

	b := mustBook(t, svc, tomCmd(seed.OilChange, mon(10, 0)))

	if b.TechnicianID != seed.TechBen || b.BayID != seed.Bay2 {
		t.Errorf("got %s/%s, want Ben/Bay 2", b.TechnicianName, b.BayName)
	}
}

// conflictStore fails every reservation with ErrConflict, which the lock makes
// impossible for same-dealership bookings but which a cross-dealership
// deadlock on one vehicle could still produce.
type conflictStore struct {
	booking.Store
	calls atomic.Int32
}

func (s *conflictStore) Reserve(context.Context, booking.ReserveRequest) (domain.Appointment, error) {
	s.calls.Add(1)
	return domain.Appointment{}, domain.ErrConflict
}

func TestBook_ConflictIsReportedAsBusyNotNoCapacity(t *testing.T) {
	store := &conflictStore{Store: seed.Memory()}
	svc, m := newService(t, store)

	_, _, err := svc.Book(context.Background(), cmd(seed.OilChange, mon(10, 0)))

	if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v, want ErrUnavailable (capacity may still be free)", err)
	}
	if got := store.calls.Load(); got != 1 {
		t.Errorf("reserve calls = %d, want 1 (no server-side retry loop)", got)
	}
	if got := m.get("conflict"); got != 1 {
		t.Errorf("conflict outcome = %d, want 1", got)
	}
}

func TestBook_Idempotency(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	c := cmd(seed.OilChange, mon(10, 0))
	c.IdempotencyKey = "req-123"

	first, replay1, err := svc.Book(context.Background(), c)
	if err != nil || replay1 {
		t.Fatalf("first: err=%v replay=%v", err, replay1)
	}
	second, replay2, err := svc.Book(context.Background(), c)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if !replay2 || second.ID != first.ID {
		t.Errorf("expected replay of %s, got %s (replay=%v)", first.ID, second.ID, replay2)
	}

	c.Start = mon(14, 0)
	if _, _, err := svc.Book(context.Background(), c); !errors.Is(err, domain.ErrIdempotencyMismatch) {
		t.Errorf("reused key with different body: err = %v, want ErrIdempotencyMismatch", err)
	}
}

func TestBook_ConcurrentRequestsNeverDoubleBook(t *testing.T) {
	store := seed.Memory()
	svc, _ := newService(t, store)
	const n = 20
	var ok, full atomic.Int32
	var wg sync.WaitGroup
	for range n {
		c := withOwnVehicle(store, seed.OilChange, mon(10, 0))
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := svc.Book(context.Background(), c)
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
	wg.Wait()
	// Two bays and two general technicians: exactly two bookings fit.
	if ok.Load() != 2 || full.Load() != n-2 {
		t.Errorf("confirmed=%d no_capacity=%d, want 2 and %d", ok.Load(), full.Load(), n-2)
	}
}

// Same burst as the PostgreSQL test, against the in-memory store: 10
// technicians and 10 bays, 25 requests for one slot, one car each.
func TestBook_BurstUsesEveryFreeTechnicianAndBay(t *testing.T) {
	store := seed.Memory()
	const resources, n = 10, 25
	large := uuid.New()
	store.AddDealership(domain.Dealership{
		ID: large, Name: "Large", Location: time.UTC,
		Opens: domain.NewClockTime(8, 0), Closes: domain.NewClockTime(18, 0),
	})
	for i := range resources {
		store.AddTechnician(large, domain.Technician{Resource: domain.Resource{ID: uuid.New(), Name: fmt.Sprintf("Tech %02d", i)}, Skills: []string{"general"}})
		store.AddBay(large, domain.Resource{ID: uuid.New(), Name: fmt.Sprintf("Bay %02d", i)})
	}
	svc, _ := newService(t, store)

	var ok, full atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		c := withOwnVehicle(store, seed.OilChange, mon(10, 0))
		c.DealershipID = large
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, err := svc.Book(context.Background(), c)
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

func TestAvailability(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	mustBook(t, svc, cmd(seed.TyreChange, mon(10, 0))) // Alice 10:00-10:45

	res, err := svc.Availability(context.Background(), seed.Dealership, seed.TyreChange, mon(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.TimeZone != "Europe/London" || res.Duration != 45*time.Minute {
		t.Errorf("time zone %q, duration %v, want Europe/London and 45m", res.TimeZone, res.Duration)
	}
	starts := res.Starts
	// 45-min tyre jobs on a 30-min grid, 08:00 to 17:00 (must end by 18:00),
	// minus 09:30 and 10:00 and 10:30 which overlap Alice's 10:00-10:45.
	for _, s := range starts {
		if s.Equal(mon(9, 30)) || s.Equal(mon(10, 0)) || s.Equal(mon(10, 30)) {
			t.Errorf("slot %v should not be available", s)
		}
	}
	if len(starts) != 19-3 {
		t.Errorf("got %d slots, want 16: %v", len(starts), starts)
	}
	if !starts[0].Equal(mon(8, 0)) || !starts[len(starts)-1].Equal(mon(17, 0)) {
		t.Errorf("first/last = %v/%v, want 08:00/17:00", starts[0], starts[len(starts)-1])
	}
}

// unavailableStore fails every reservation as if the dealership lock timed out.
type unavailableStore struct {
	booking.Store
	inserts atomic.Int32
}

func (s *unavailableStore) Reserve(context.Context, booking.ReserveRequest) (domain.Appointment, error) {
	s.inserts.Add(1)
	return domain.Appointment{}, domain.ErrUnavailable
}

func TestBook_LockTimeoutIsNotRetried(t *testing.T) {
	store := &unavailableStore{Store: seed.Memory()}
	svc, m := newService(t, store)

	_, _, err := svc.Book(context.Background(), cmd(seed.OilChange, mon(10, 0)))

	if !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
	if got := store.inserts.Load(); got != 1 {
		t.Errorf("reserve calls = %d, want 1 (retrying would pile up on the lock)", got)
	}
	if got := m.get("unavailable"); got != 1 {
		t.Errorf("unavailable outcome = %d, want 1", got)
	}
}

// Only Alice does tyres, so one tyre job fits at 10:00. Concurrent copies of
// one request (same key) must all get that booking back, not "no capacity".
func TestBook_ConcurrentRetriesWhenOnlyOnePairIsFree(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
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
			a, _, err := svc.Book(context.Background(), c)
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

func TestBook_IdempotencyKeysAreScopedPerCustomer(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	jane := cmd(seed.OilChange, mon(10, 0))
	jane.IdempotencyKey = "1"
	tom := tomCmd(seed.OilChange, mon(10, 0))
	tom.IdempotencyKey = "1"
	a := mustBook(t, svc, jane)
	b, replayed, err := svc.Book(context.Background(), tom)
	if err != nil || replayed || a.ID == b.ID {
		t.Fatalf("tom: %+v replayed=%v err=%v, want his own booking", b, replayed, err)
	}
}

func TestNotFoundErrorsNameWhatIsMissing(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	c := cmd(seed.OilChange, mon(10, 0))
	c.VehicleID = uuid.MustParse("f1000000-0000-0000-0000-0000000000ff")
	_, _, err := svc.Book(context.Background(), c)
	var nf *domain.NotFoundError
	if !errors.As(err, &nf) || nf.Entity != "vehicle" || nf.ID != c.VehicleID || !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("err = %v, want a NotFoundError for the vehicle", err)
	}
	id := uuid.New()
	if _, err := svc.Get(context.Background(), id); err == nil || err.Error() != "appointment "+id.String()+" does not exist" {
		t.Errorf("Get: err = %v", err)
	}
}

func TestNoCapacityNamesTheSlotAndCreatedAtIsWholeSeconds(t *testing.T) {
	store := seed.Memory()
	svc := booking.New(store, booking.WithClock(func() time.Time { return fixedNow.Add(1500 * time.Millisecond) }))
	a := mustBook(t, svc, cmd(seed.TyreChange, mon(10, 0)))
	if !a.CreatedAt.Equal(a.CreatedAt.Truncate(time.Second)) {
		t.Errorf("created_at = %v, want whole seconds", a.CreatedAt)
	}
	_, _, err := svc.Book(context.Background(), tomCmd(seed.TyreChange, mon(10, 15)))
	var noCap *domain.NoCapacityError
	if !errors.As(err, &noCap) || !noCap.Slot.Start.Equal(mon(10, 15)) || !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v, want a NoCapacityError for 10:15", err)
	}
}

func TestReferenceDataIsSortedByName(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	sts, err := svc.ServiceTypes(context.Background())
	if err != nil || len(sts) != 4 || sts[0].Name != "Annual service" || sts[3].Name != "Tyre replacement" {
		t.Errorf("service types = %v, %v", sts, err)
	}
	ds, err := svc.Dealerships(context.Background())
	if err != nil || len(ds) != 1 || ds[0].ID != seed.Dealership {
		t.Errorf("dealerships = %v, %v", ds, err)
	}
}

func TestCustomerVehicles(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	vs, err := svc.CustomerVehicles(context.Background(), seed.CustomerTom)
	if err != nil || len(vs) != 1 || vs[0].ID != seed.VehicleTom {
		t.Errorf("Tom's vehicles = %v, %v", vs, err)
	}
	unknown := uuid.New()
	_, err = svc.CustomerVehicles(context.Background(), unknown)
	var nf *domain.NotFoundError
	if !errors.As(err, &nf) || nf.Entity != "customer" {
		t.Errorf("unknown customer: err = %v, want a NotFoundError for the customer", err)
	}
}

// The day schedule is the dealership's own calendar day, in start order, and
// can be filtered by status.
func TestDaySchedule(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	late := mustBook(t, svc, tomCmd(seed.OilChange, mon(11, 0)))
	early := mustBook(t, svc, cmd(seed.OilChange, mon(9, 0)))
	mustBook(t, svc, cmd(seed.OilChange, mon(9, 0).AddDate(0, 0, 1))) // Tuesday: another day
	if _, err := svc.Cancel(context.Background(), late.ID); err != nil {
		t.Fatal(err)
	}

	day, err := svc.DaySchedule(context.Background(), seed.Dealership, mon(0, 0), "")
	if err != nil {
		t.Fatal(err)
	}
	if day.TimeZone != "Europe/London" || len(day.Appointments) != 2 || day.Appointments[0].ID != early.ID || day.Appointments[1].ID != late.ID {
		t.Errorf("Monday = %+v", day)
	}
	confirmed, _ := svc.DaySchedule(context.Background(), seed.Dealership, mon(0, 0), domain.StatusConfirmed)
	if len(confirmed.Appointments) != 1 || confirmed.Appointments[0].ID != early.ID {
		t.Errorf("confirmed only = %+v", confirmed.Appointments)
	}
	if _, err := svc.DaySchedule(context.Background(), uuid.New(), mon(0, 0), ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown dealership: err = %v", err)
	}

	mine, _, err := svc.CustomerAppointments(context.Background(), seed.CustomerJane, nil, 50)
	if err != nil || len(mine) != 2 || mine[0].ID != early.ID {
		t.Errorf("Jane's appointments = %v, %v", mine, err)
	}
}

// In Los Angeles, a 17:00 Monday booking is 01:00 Tuesday in UTC. The day
// schedule must follow the dealership's day, not the UTC day.
func TestDayScheduleUsesTheDealershipsLocalDay(t *testing.T) {
	store := seed.Memory()
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	dealer := uuid.New()
	store.AddDealership(domain.Dealership{ID: dealer, Name: "LA", Location: la, Opens: domain.NewClockTime(8, 0), Closes: domain.NewClockTime(18, 0)})
	store.AddTechnician(dealer, domain.Technician{Resource: domain.Resource{ID: uuid.New(), Name: "Dan"}, Skills: []string{"general"}})
	store.AddBay(dealer, domain.Resource{ID: uuid.New(), Name: "Bay A"})
	svc, _ := newService(t, store)

	c := cmd(seed.OilChange, time.Date(2026, 12, 7, 17, 0, 0, 0, la)) // Monday 17:00 local = Tuesday 01:00 UTC
	c.DealershipID = dealer
	a := mustBook(t, svc, c)

	monday, err := svc.DaySchedule(context.Background(), dealer, time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), "")
	if err != nil || len(monday.Appointments) != 1 || monday.Appointments[0].ID != a.ID {
		t.Errorf("Monday = %+v, %v; want the 17:00 booking", monday.Appointments, err)
	}
	tuesday, _ := svc.DaySchedule(context.Background(), dealer, time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), "")
	if len(tuesday.Appointments) != 0 {
		t.Errorf("Tuesday = %+v, want empty (the booking is on Monday local time)", tuesday.Appointments)
	}
}

func TestCancel_NotAfterTheAppointmentStarted(t *testing.T) {
	store := seed.Memory()
	svc, _ := newService(t, store)
	a := mustBook(t, svc, cmd(seed.OilChange, mon(10, 0)))

	during := booking.New(store, booking.WithClock(func() time.Time { return mon(10, 30) }))
	if _, err := during.Cancel(context.Background(), a.ID); !errors.Is(err, domain.ErrAppointmentStarted) {
		t.Errorf("cancel during the job: err = %v, want ErrAppointmentStarted", err)
	}
	if _, err := svc.Cancel(context.Background(), a.ID); err != nil {
		t.Errorf("cancel before the start: %v", err)
	}
	// Already cancelled stays "already cancelled", even after the start time.
	if _, err := during.Cancel(context.Background(), a.ID); !errors.Is(err, domain.ErrAlreadyCancelled) {
		t.Errorf("second cancel: err = %v, want ErrAlreadyCancelled", err)
	}
}

// A service no technician here can do is a 422 that will never succeed, not
// "no capacity, try later".
func TestBook_ServiceNotOfferedAtTheDealership(t *testing.T) {
	store := seed.Memory()
	dealer := uuid.New()
	store.AddDealership(domain.Dealership{ID: dealer, Name: "Small", Location: time.UTC, Opens: domain.NewClockTime(8, 0), Closes: domain.NewClockTime(18, 0)})
	store.AddTechnician(dealer, domain.Technician{Resource: domain.Resource{ID: uuid.New(), Name: "Dan"}, Skills: []string{"general"}})
	store.AddBay(dealer, domain.Resource{ID: uuid.New(), Name: "Bay A"})
	svc, m := newService(t, store)

	c := cmd(seed.TyreChange, mon(10, 0))
	c.DealershipID = dealer
	if _, _, err := svc.Book(context.Background(), c); !errors.Is(err, domain.ErrServiceNotOffered) || errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v, want ErrServiceNotOffered", err)
	}
	if m.get("not_offered") != 1 {
		t.Errorf("not_offered outcome = %d, want 1", m.get("not_offered"))
	}
}

// Pages follow (start, id) order without gaps or repeats, and the last page
// has no cursor.
func TestCustomerAppointmentsArePaged(t *testing.T) {
	svc, _ := newService(t, seed.Memory())
	var want []uuid.UUID
	for _, h := range []int{9, 11, 13, 15, 17} { // booked in this order, read back in start order
		want = append(want, mustBook(t, svc, cmd(seed.TyreChange, mon(h, 0))).ID)
	}
	var got []uuid.UUID
	var after *booking.AppointmentCursor
	for pages := 0; ; pages++ {
		page, next, err := svc.CustomerAppointments(context.Background(), seed.CustomerJane, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range page {
			got = append(got, a.ID)
		}
		if next == nil {
			if pages != 2 || len(page) != 1 {
				t.Errorf("last page: pages=%d size=%d, want the third page with 1 item", pages, len(page))
			}
			break
		}
		after = next
	}
	if !slices.Equal(got, want) {
		t.Errorf("paged = %v, want %v", got, want)
	}
}
