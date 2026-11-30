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
	// by name, each with their confirmed bookings overlapping window.
	LoadCapacity(ctx context.Context, dealershipID uuid.UUID, window domain.Interval) (domain.Capacity, error)
	// InsertAppointment must be atomic and return domain.ErrConflict if the
	// technician or bay already has an overlapping confirmed booking,
	// domain.ErrVehicleAlreadyBooked if the vehicle does, and
	// domain.ErrDuplicateIdempotency if the idempotency key is taken.
	InsertAppointment(ctx context.Context, a domain.Appointment) error
	GetAppointment(ctx context.Context, id uuid.UUID) (domain.Appointment, error)
	GetAppointmentByIdempotencyKey(ctx context.Context, key string) (domain.Appointment, error)
	// CancelAppointment sets status to cancelled. Returns domain.ErrAlreadyCancelled
	// if it was not confirmed.
	CancelAppointment(ctx context.Context, id uuid.UUID) (domain.Appointment, error)
}

// Metrics is the narrow observability port the service reports into.
type Metrics interface {
	BookingOutcome(outcome string)
}

type noopMetrics struct{}

func (noopMetrics) BookingOutcome(string) {}

// Service implements the booking use cases.
type Service struct {
	store       Store
	log         *slog.Logger
	metrics     Metrics
	now         func() time.Time
	maxAttempts int
	slotStep    time.Duration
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
		store:       store,
		log:         slog.Default(),
		metrics:     noopMetrics{},
		now:         time.Now,
		maxAttempts: 3,
		slotStep:    30 * time.Minute,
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
		existing, err := s.store.GetAppointmentByIdempotencyKey(ctx, cmd.IdempotencyKey)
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

	// Optimistic allocation: read capacity, pick, insert. The database
	// rejects the insert if another request took the resource meanwhile;
	// we then re-read and pick the next free pair.
	for attempt := 1; attempt <= s.maxAttempts; attempt++ {
		capacity, err := s.store.LoadCapacity(ctx, dealer.ID, slot)
		if err != nil {
			return domain.Appointment{}, false, err
		}
		alloc, ok := domain.PickResources(capacity, st.RequiredSkill, slot)
		if !ok {
			s.metrics.BookingOutcome("no_capacity")
			return domain.Appointment{}, false, domain.ErrNoCapacity
		}
		appt := domain.Appointment{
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
		}
		err = s.store.InsertAppointment(ctx, appt)
		switch {
		case err == nil:
			s.metrics.BookingOutcome("confirmed")
			s.log.InfoContext(ctx, "appointment confirmed",
				"appointment_id", appt.ID, "technician_id", appt.TechnicianID,
				"bay_id", appt.BayID, "attempt", attempt)
			return appt, false, nil
		case errors.Is(err, domain.ErrConflict):
			s.metrics.BookingOutcome("conflict_retry")
			s.log.WarnContext(ctx, "booking conflict, retrying", "attempt", attempt)
			continue
		case errors.Is(err, domain.ErrUnavailable):
			s.metrics.BookingOutcome("unavailable")
			return domain.Appointment{}, false, err
		case errors.Is(err, domain.ErrVehicleAlreadyBooked):
			s.metrics.BookingOutcome("vehicle_already_booked")
			return domain.Appointment{}, false, err
		case errors.Is(err, domain.ErrDuplicateIdempotency):
			// A concurrent request with the same key won the race.
			existing, gerr := s.store.GetAppointmentByIdempotencyKey(ctx, cmd.IdempotencyKey)
			if gerr != nil {
				return domain.Appointment{}, false, gerr
			}
			return s.replay(existing, cmd)
		default:
			s.metrics.BookingOutcome("error")
			return domain.Appointment{}, false, err
		}
	}
	// Every attempt lost a race: the slot is heavily contended. Report it as
	// no capacity so the client picks another time.
	s.metrics.BookingOutcome("no_capacity")
	return domain.Appointment{}, false, domain.ErrNoCapacity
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
