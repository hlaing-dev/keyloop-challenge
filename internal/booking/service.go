// Package booking contains the scheduler use cases. It depends on the Store
// port, not on a concrete database.
package booking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Store is the persistence port. Implementations: store/postgres (production)
// and store/memory (tests, local experiments).
type Store interface {
	GetDealership(ctx context.Context, id uuid.UUID) (domain.Dealership, error)
	GetServiceType(ctx context.Context, id uuid.UUID) (domain.ServiceType, error)
	GetVehicle(ctx context.Context, id uuid.UUID) (domain.Vehicle, error)
	// LoadCapacity returns all technicians and bays of the dealership ordered
	// by name, each with their confirmed bookings overlapping window. It takes
	// no locks; Availability uses it.
	LoadCapacity(ctx context.Context, dealershipID uuid.UUID, window domain.Interval) (domain.Capacity, error)
	// Reserve books one appointment atomically; see ReserveRequest.
	Reserve(ctx context.Context, r ReserveRequest) (domain.Appointment, error)
	GetAppointment(ctx context.Context, id uuid.UUID) (domain.Appointment, error)
	// GetAppointmentByIdempotencyKey finds the appointment a customer created
	// with key. Keys are scoped per customer.
	GetAppointmentByIdempotencyKey(ctx context.Context, customerID uuid.UUID, key string) (domain.Appointment, error)
	// CancelAppointment sets status to cancelled. Returns domain.ErrAlreadyCancelled
	// if it was not confirmed.
	CancelAppointment(ctx context.Context, id uuid.UUID) (domain.Appointment, error)
}

// ReserveRequest is one booking attempt. While holding the dealership's write
// lock, the store:
//
//  1. returns domain.ErrDuplicateIdempotency if the customer already has an
//     appointment with IdempotencyKey (so a retry is answered with the
//     original booking even when the slot has filled up since);
//  2. loads capacity for Slot and calls Pick, returning Pick's error
//     unchanged (for example domain.ErrNoCapacity);
//  3. inserts the appointment Pick returns.
//
// No other booking for the same dealership can run in between, so Pick sees
// every committed booking. Insert errors: domain.ErrVehicleAlreadyBooked,
// domain.ErrDuplicateIdempotency, domain.ErrUnavailable (lock or statement
// timeout, or too many bookings already waiting at this dealership), and
// domain.ErrConflict if a technician or bay constraint still fires, which
// only a writer that bypasses the lock can cause.
type ReserveRequest struct {
	DealershipID   uuid.UUID
	Slot           domain.Interval
	CustomerID     uuid.UUID
	IdempotencyKey string // empty when the client sent none
	Pick           func(domain.Capacity) (domain.Appointment, error)
}

// Metrics is the narrow observability port the service reports into.
type Metrics interface {
	BookingOutcome(outcome string)
}

type noopMetrics struct{}

func (noopMetrics) BookingOutcome(string) {}

// Service implements the booking use cases.
type Service struct {
	store    Store
	log      *slog.Logger
	metrics  Metrics
	now      func() time.Time
	slotStep time.Duration
}

// Option configures a Service.
type Option func(*Service)

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithMetrics sets the metrics sink.
func WithMetrics(m Metrics) Option { return func(s *Service) { s.metrics = m } }

// WithLogger sets the logger.
func WithLogger(l *slog.Logger) Option { return func(s *Service) { s.log = l } }

// New builds a Service.
func New(store Store, opts ...Option) *Service {
	s := &Service{
		store:    store,
		log:      slog.Default(),
		metrics:  noopMetrics{},
		now:      time.Now,
		slotStep: 30 * time.Minute,
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// BookCommand is the input to Book.
type BookCommand struct {
	DealershipID   uuid.UUID
	CustomerID     uuid.UUID
	VehicleID      uuid.UUID
	ServiceTypeID  uuid.UUID
	Start          time.Time
	IdempotencyKey string
}

// Book reserves a qualified technician and a service bay for the whole
// service duration and persists a confirmed appointment. The boolean result
// is true when an earlier booking was returned for a repeated idempotency key.
func (s *Service) Book(ctx context.Context, cmd BookCommand) (domain.Appointment, bool, error) {
	if cmd.IdempotencyKey != "" {
		existing, err := s.store.GetAppointmentByIdempotencyKey(ctx, cmd.CustomerID, cmd.IdempotencyKey)
		switch {
		case err == nil:
			return s.replay(existing, cmd)
		case !errors.Is(err, domain.ErrNotFound):
			return domain.Appointment{}, false, err
		}
	}

	dealer, st, err := s.loadAndValidate(ctx, cmd)
	if err != nil {
		s.metrics.BookingOutcome(outcomeOf(err))
		return domain.Appointment{}, false, err
	}
	slot := domain.Interval{Start: cmd.Start.UTC(), End: cmd.Start.UTC().Add(st.Duration)}
	if !dealer.WithinOpeningHours(slot) {
		s.metrics.BookingOutcome("outside_opening_hours")
		return domain.Appointment{}, false, domain.ErrOutsideOpeningHours
	}

	// Allocation runs inside the store's per-dealership lock: read capacity,
	// pick the first free qualified technician and free bay, insert. Because
	// no other booking for this dealership can commit in between, every free
	// pair is usable and "no capacity" means exactly that. The database
	// exclusion constraints remain the final guarantee.
	appt, err := s.store.Reserve(ctx, ReserveRequest{
		DealershipID: dealer.ID, Slot: slot, CustomerID: cmd.CustomerID, IdempotencyKey: cmd.IdempotencyKey,
		Pick: func(c domain.Capacity) (domain.Appointment, error) {
			alloc, ok := domain.PickResources(c, st.RequiredSkill, slot)
			if !ok {
				return domain.Appointment{}, domain.ErrNoCapacity
			}
			return domain.Appointment{
				ID:             uuid.New(),
				DealershipID:   dealer.ID,
				CustomerID:     cmd.CustomerID,
				VehicleID:      cmd.VehicleID,
				ServiceTypeID:  st.ID,
				TechnicianID:   alloc.Technician.ID,
				TechnicianName: alloc.Technician.Name,
				BayID:          alloc.Bay.ID,
				BayName:        alloc.Bay.Name,
				Slot:           slot,
				Status:         domain.StatusConfirmed,
				IdempotencyKey: cmd.IdempotencyKey,
				CreatedAt:      s.now().UTC(),
			}, nil
		},
	})
	switch {
	case err == nil:
		s.metrics.BookingOutcome("confirmed")
		s.log.InfoContext(ctx, "appointment confirmed",
			"appointment_id", appt.ID, "technician_id", appt.TechnicianID, "bay_id", appt.BayID)
		return appt, false, nil
	case errors.Is(err, domain.ErrNoCapacity):
		s.metrics.BookingOutcome("no_capacity")
		return domain.Appointment{}, false, err
	case errors.Is(err, domain.ErrVehicleAlreadyBooked):
		s.metrics.BookingOutcome("vehicle_already_booked")
		return domain.Appointment{}, false, err
	case errors.Is(err, domain.ErrUnavailable):
		s.metrics.BookingOutcome("unavailable")
		return domain.Appointment{}, false, err
	case errors.Is(err, domain.ErrConflict):
		// Only a writer that bypasses the dealership lock can cause this.
		// Capacity may still be free, so do not claim "no capacity": ask the
		// client to retry, which its Idempotency-Key makes safe.
		s.metrics.BookingOutcome("conflict")
		s.log.WarnContext(ctx, "booking conflict despite dealership lock", "error", err)
		return domain.Appointment{}, false, fmt.Errorf("%w: %v", domain.ErrUnavailable, err)
	case errors.Is(err, domain.ErrDuplicateIdempotency):
		// An earlier or concurrent request with the same key already booked.
		existing, gerr := s.store.GetAppointmentByIdempotencyKey(ctx, cmd.CustomerID, cmd.IdempotencyKey)
		if gerr != nil {
			return domain.Appointment{}, false, gerr
		}
		return s.replay(existing, cmd)
	default:
		s.metrics.BookingOutcome("error")
		return domain.Appointment{}, false, err
	}
}

func (s *Service) replay(existing domain.Appointment, cmd BookCommand) (domain.Appointment, bool, error) {
	same := existing.DealershipID == cmd.DealershipID &&
		existing.CustomerID == cmd.CustomerID &&
		existing.VehicleID == cmd.VehicleID &&
		existing.ServiceTypeID == cmd.ServiceTypeID &&
		existing.Slot.Start.Equal(cmd.Start)
	if !same {
		return domain.Appointment{}, false, domain.ErrIdempotencyMismatch
	}
	s.metrics.BookingOutcome("idempotent_replay")
	return existing, true, nil
}

func (s *Service) loadAndValidate(ctx context.Context, cmd BookCommand) (domain.Dealership, domain.ServiceType, error) {
	if cmd.Start.Before(s.now()) {
		return domain.Dealership{}, domain.ServiceType{}, domain.ErrStartInPast
	}
	dealer, err := s.store.GetDealership(ctx, cmd.DealershipID)
	if err != nil {
		return domain.Dealership{}, domain.ServiceType{}, fmt.Errorf("dealership: %w", err)
	}
	st, err := s.store.GetServiceType(ctx, cmd.ServiceTypeID)
	if err != nil {
		return domain.Dealership{}, domain.ServiceType{}, fmt.Errorf("service type: %w", err)
	}
	v, err := s.store.GetVehicle(ctx, cmd.VehicleID)
	if err != nil {
		return domain.Dealership{}, domain.ServiceType{}, fmt.Errorf("vehicle: %w", err)
	}
	if v.CustomerID != cmd.CustomerID {
		return domain.Dealership{}, domain.ServiceType{}, domain.ErrVehicleNotOwned
	}
	return dealer, st, nil
}

func outcomeOf(err error) string {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrStartInPast), errors.Is(err, domain.ErrVehicleNotOwned):
		return "rejected"
	default:
		return "error"
	}
}

// Availability lists bookable start times for a service type on a local
// calendar date at a dealership.
func (s *Service) Availability(ctx context.Context, dealershipID, serviceTypeID uuid.UUID, date time.Time) ([]time.Time, error) {
	dealer, err := s.store.GetDealership(ctx, dealershipID)
	if err != nil {
		return nil, fmt.Errorf("dealership: %w", err)
	}
	st, err := s.store.GetServiceType(ctx, serviceTypeID)
	if err != nil {
		return nil, fmt.Errorf("service type: %w", err)
	}
	y, m, d := date.Date()
	window := dealer.DayWindow(y, m, d)
	capacity, err := s.store.LoadCapacity(ctx, dealer.ID, window)
	if err != nil {
		return nil, err
	}
	return domain.AvailableStarts(dealer, y, m, d, st, capacity, s.slotStep, s.now()), nil
}

// Get returns one appointment.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (domain.Appointment, error) {
	return s.store.GetAppointment(ctx, id)
}

// Cancel cancels a confirmed appointment and frees its resources.
func (s *Service) Cancel(ctx context.Context, id uuid.UUID) (domain.Appointment, error) {
	a, err := s.store.CancelAppointment(ctx, id)
	if err == nil {
		s.log.InfoContext(ctx, "appointment cancelled", "appointment_id", id)
	}
	return a, err
}
