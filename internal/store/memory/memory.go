// Package memory is an in-memory booking.Store. It enforces the same
// no-overlap rules as the Postgres exclusion constraints (technician, bay and
// vehicle), under a mutex, so it is a faithful fake for service and HTTP tests.
package memory

import (
	"context"
	"sort"
	"sync"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Store is safe for concurrent use.
type Store struct {
	mu           sync.Mutex
	dealerships  map[uuid.UUID]domain.Dealership
	serviceTypes map[uuid.UUID]domain.ServiceType
	vehicles     map[uuid.UUID]domain.Vehicle
	technicians  map[uuid.UUID][]domain.Technician // by dealership
	bays         map[uuid.UUID][]domain.Resource   // by dealership
	appts        map[uuid.UUID]domain.Appointment

	// BeforeInsert, if set, runs inside InsertAppointment before the overlap
	// check. Tests use it to simulate a concurrent booking winning a race.
	BeforeInsert func(s *Store, a domain.Appointment)
}

// New returns an empty store.
func New() *Store {
	return &Store{
		dealerships:  map[uuid.UUID]domain.Dealership{},
		serviceTypes: map[uuid.UUID]domain.ServiceType{},
		vehicles:     map[uuid.UUID]domain.Vehicle{},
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
	return c, nil
}

// InsertAppointment implements booking.Store.
func (s *Store) InsertAppointment(_ context.Context, a domain.Appointment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.BeforeInsert != nil {
		hook := s.BeforeInsert
		s.BeforeInsert = nil // run once
		hook(s, a)
	}
	for _, e := range s.appts {
		if a.IdempotencyKey != "" && e.IdempotencyKey == a.IdempotencyKey {
			return domain.ErrDuplicateIdempotency
		}
	}
	// A vehicle clash wins over a resource clash: retrying with another
	// technician or bay cannot fix it.
	resourceTaken := false
	for _, e := range s.appts {
		if e.Status != domain.StatusConfirmed || !e.Slot.Overlaps(a.Slot) {
			continue
		}
		if e.VehicleID == a.VehicleID {
			return domain.ErrVehicleAlreadyBooked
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

// PutAppointmentUnlocked stores an appointment without checks. Only for use
// inside a BeforeInsert hook, where the lock is already held.
func (s *Store) PutAppointmentUnlocked(a domain.Appointment) { s.appts[a.ID] = a }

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
func (s *Store) GetAppointmentByIdempotencyKey(_ context.Context, key string) (domain.Appointment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.appts {
		if a.IdempotencyKey == key {
			return a, nil
		}
	}
	return domain.Appointment{}, domain.ErrNotFound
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
