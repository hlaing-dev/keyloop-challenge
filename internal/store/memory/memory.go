// Package memory is an in-memory booking.Store. It enforces the same
// no-overlap rules as the Postgres exclusion constraints (technician, bay and
// vehicle), and like Postgres it reads capacity, picks and inserts as one
// atomic step (here under a mutex), so it is a faithful fake for service and
// HTTP tests. It cannot reproduce PostgreSQL's locking behaviour; the
// concurrency guarantees are proven by the PostgreSQL integration tests.
package memory

import (
	"context"
	"sort"
	"sync"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Store is safe for concurrent use.
type Store struct {
	mu           sync.Mutex
	dealerships  map[uuid.UUID]domain.Dealership
	serviceTypes map[uuid.UUID]domain.ServiceType
	vehicles     map[uuid.UUID]domain.Vehicle
	customers    map[uuid.UUID]domain.Customer
	technicians  map[uuid.UUID][]domain.Technician // by dealership
	bays         map[uuid.UUID][]domain.Resource   // by dealership
	appts        map[uuid.UUID]domain.Appointment
}

// New returns an empty store.
func New() *Store {
	return &Store{
		dealerships:  map[uuid.UUID]domain.Dealership{},
		serviceTypes: map[uuid.UUID]domain.ServiceType{},
		vehicles:     map[uuid.UUID]domain.Vehicle{},
		customers:    map[uuid.UUID]domain.Customer{},
		technicians:  map[uuid.UUID][]domain.Technician{},
		bays:         map[uuid.UUID][]domain.Resource{},
		appts:        map[uuid.UUID]domain.Appointment{},
	}
}

// AddDealership seeds a dealership.
func (s *Store) AddDealership(d domain.Dealership) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dealerships[d.ID] = d
}

// AddServiceType seeds a service type.
func (s *Store) AddServiceType(st domain.ServiceType) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serviceTypes[st.ID] = st
}

// AddCustomer seeds a customer.
func (s *Store) AddCustomer(c domain.Customer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.customers[c.ID] = c
}

// AddVehicle seeds a vehicle.
func (s *Store) AddVehicle(v domain.Vehicle) { s.mu.Lock(); defer s.mu.Unlock(); s.vehicles[v.ID] = v }

// AddTechnician seeds a technician at a dealership.
func (s *Store) AddTechnician(dealershipID uuid.UUID, t domain.Technician) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.technicians[dealershipID] = append(s.technicians[dealershipID], t)
}

// AddBay seeds a bay at a dealership.
func (s *Store) AddBay(dealershipID uuid.UUID, b domain.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bays[dealershipID] = append(s.bays[dealershipID], b)
}

// GetDealership implements booking.Store.
func (s *Store) GetDealership(_ context.Context, id uuid.UUID) (domain.Dealership, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.dealerships[id]
	if !ok {
		return d, domain.ErrNotFound
	}
	return d, nil
}

// GetServiceType implements booking.Store.
func (s *Store) GetServiceType(_ context.Context, id uuid.UUID) (domain.ServiceType, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.serviceTypes[id]
	if !ok {
		return st, domain.ErrNotFound
	}
	return st, nil
}

// GetVehicle implements booking.Store.
func (s *Store) GetVehicle(_ context.Context, id uuid.UUID) (domain.Vehicle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vehicles[id]
	if !ok {
		return v, domain.ErrNotFound
	}
	return v, nil
}

// LoadCapacity implements booking.Store.
func (s *Store) LoadCapacity(_ context.Context, dealershipID uuid.UUID, window domain.Interval) (domain.Capacity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity(dealershipID, window), nil
}

// Reserve implements booking.Store: idempotency check, read, pick and insert
// under one lock.
func (s *Store) Reserve(_ context.Context, r booking.ReserveRequest) (domain.Appointment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.IdempotencyKey != "" {
		if _, ok := s.byIdempotencyKey(r.CustomerID, r.IdempotencyKey); ok {
			return domain.Appointment{}, domain.ErrDuplicateIdempotency
		}
	}
	a, err := r.Pick(s.capacity(r.DealershipID, r.Slot))
	if err != nil {
		return domain.Appointment{}, err
	}
	if err := s.insert(a); err != nil {
		return domain.Appointment{}, err
	}
	return a, nil
}

func (s *Store) capacity(dealershipID uuid.UUID, window domain.Interval) domain.Capacity {
	busy := func(match func(domain.Appointment) bool) []domain.Interval {
		var out []domain.Interval
		for _, a := range s.appts {
			if a.Status == domain.StatusConfirmed && match(a) && a.Slot.Overlaps(window) {
				out = append(out, a.Slot)
			}
		}
		return out
	}
	var c domain.Capacity
	for _, t := range s.technicians[dealershipID] {
		t.Busy = busy(func(a domain.Appointment) bool { return a.TechnicianID == t.ID })
		c.Technicians = append(c.Technicians, t)
	}
	for _, b := range s.bays[dealershipID] {
		b.Busy = busy(func(a domain.Appointment) bool { return a.BayID == b.ID })
		c.Bays = append(c.Bays, b)
	}
	sort.Slice(c.Technicians, func(i, j int) bool { return c.Technicians[i].Name < c.Technicians[j].Name })
	sort.Slice(c.Bays, func(i, j int) bool { return c.Bays[i].Name < c.Bays[j].Name })
	return c
}

// insert applies the same rules as the PostgreSQL constraints. The caller
// holds the lock.
func (s *Store) insert(a domain.Appointment) error {
	if a.IdempotencyKey != "" {
		if _, ok := s.byIdempotencyKey(a.CustomerID, a.IdempotencyKey); ok {
			return domain.ErrDuplicateIdempotency
		}
	}
	// A vehicle clash wins over a resource clash: another technician or bay
	// cannot fix it.
	resourceTaken := false
	for _, e := range s.appts {
		if e.Status != domain.StatusConfirmed || !e.Slot.Overlaps(a.Slot) {
			continue
		}
		if e.VehicleID == a.VehicleID {
			return &domain.VehicleBookedError{AppointmentID: e.ID, Slot: e.Slot}
		}
		if e.TechnicianID == a.TechnicianID || e.BayID == a.BayID {
			resourceTaken = true
		}
	}
	if resourceTaken {
		return domain.ErrConflict
	}
	s.appts[a.ID] = a
	return nil
}

// GetAppointment implements booking.Store.
func (s *Store) GetAppointment(_ context.Context, id uuid.UUID) (domain.Appointment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.appts[id]
	if !ok {
		return a, domain.ErrNotFound
	}
	return a, nil
}

// GetAppointmentByIdempotencyKey implements booking.Store.
func (s *Store) GetAppointmentByIdempotencyKey(_ context.Context, customerID uuid.UUID, key string) (domain.Appointment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.byIdempotencyKey(customerID, key); ok {
		return a, nil
	}
	return domain.Appointment{}, domain.ErrNotFound
}

// byIdempotencyKey mirrors UNIQUE (customer_id, idempotency_key). The caller
// holds the lock.
func (s *Store) byIdempotencyKey(customerID uuid.UUID, key string) (domain.Appointment, bool) {
	for _, a := range s.appts {
		if a.CustomerID == customerID && a.IdempotencyKey == key {
			return a, true
		}
	}
	return domain.Appointment{}, false
}

// CancelAppointment implements booking.Store.
func (s *Store) CancelAppointment(_ context.Context, id uuid.UUID) (domain.Appointment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.appts[id]
	if !ok {
		return a, domain.ErrNotFound
	}
	if a.Status != domain.StatusConfirmed {
		return a, domain.ErrAlreadyCancelled
	}
	a.Status = domain.StatusCancelled
	s.appts[a.ID] = a
	return a, nil
}

// ListDealerships implements booking.Store.
func (s *Store) ListDealerships(context.Context) ([]domain.Dealership, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.Dealership, 0, len(s.dealerships))
	for _, d := range s.dealerships {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ListServiceTypes implements booking.Store.
func (s *Store) ListServiceTypes(context.Context) ([]domain.ServiceType, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.ServiceType, 0, len(s.serviceTypes))
	for _, st := range s.serviceTypes {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// GetCustomer implements booking.Store.
func (s *Store) GetCustomer(_ context.Context, id uuid.UUID) (domain.Customer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.customers[id]
	if !ok {
		return c, domain.ErrNotFound
	}
	return c, nil
}

// ListVehicles implements booking.Store.
func (s *Store) ListVehicles(_ context.Context, customerID uuid.UUID) ([]domain.Vehicle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Vehicle{}
	for _, v := range s.vehicles {
		if v.CustomerID == customerID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Make+out[i].Model < out[j].Make+out[j].Model })
	return out, nil
}

// ListAppointments implements booking.Store.
func (s *Store) ListAppointments(_ context.Context, f booking.AppointmentFilter) ([]domain.Appointment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Appointment{}
	for _, a := range s.appts {
		switch {
		case f.DealershipID != uuid.Nil && a.DealershipID != f.DealershipID,
			f.Status != "" && a.Status != f.Status,
			!f.Overlapping.Start.IsZero() && !a.Slot.Overlaps(f.Overlapping):
			continue
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Slot.Start.Equal(out[j].Slot.Start) {
			return out[i].Slot.Start.Before(out[j].Slot.Start)
		}
		return out[i].TechnicianName < out[j].TechnicianName
	})
	return out, nil
}

// ListCustomerAppointments implements booking.Store.
func (s *Store) ListCustomerAppointments(_ context.Context, customerID uuid.UUID, after *booking.AppointmentCursor, limit int) ([]domain.Appointment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []domain.Appointment{}
	for _, a := range s.appts {
		if a.CustomerID == customerID {
			out = append(out, a)
		}
	}
	less := func(a, b domain.Appointment) bool {
		if !a.Slot.Start.Equal(b.Slot.Start) {
			return a.Slot.Start.Before(b.Slot.Start)
		}
		return a.ID.String() < b.ID.String()
	}
	sort.Slice(out, func(i, j int) bool { return less(out[i], out[j]) })
	if after != nil {
		cut := domain.Appointment{ID: after.ID, Slot: domain.Interval{Start: after.Start}}
		i := sort.Search(len(out), func(i int) bool { return less(cut, out[i]) })
		out = out[i:]
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
