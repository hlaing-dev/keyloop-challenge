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
	if appt, replayed, err := s.replayIfSeen(ctx, cmd); replayed || err != nil {
		return appt, replayed, err
	}
	dealer, st, slot, err := s.validate(ctx, cmd)
	if err != nil {
		return domain.Appointment{}, false, err
	}
	// Allocation runs inside the store's per-dealership lock (see
	// ReserveRequest), so every free pair is usable and "no capacity" means
	// exactly that. The database exclusion constraints remain the final
	// guarantee.
	appt, err := s.store.Reserve(ctx, ReserveRequest{
		DealershipID:   cmd.DealershipID,
		Slot:           slot,
		CustomerID:     cmd.CustomerID,
		IdempotencyKey: cmd.IdempotencyKey,
		Pick:           s.allocate(cmd, dealer, st, slot),
	})
	if errors.Is(err, domain.ErrDuplicateIdempotency) {
		// An earlier or concurrent request with the same key already booked.
		return s.replayStored(ctx, cmd)
	}
	if err != nil {
		return domain.Appointment{}, false, s.reservationFailed(ctx, err)
	}
	s.metrics.BookingOutcome("confirmed")
	s.log.InfoContext(ctx, "appointment confirmed",
		"appointment_id", appt.ID, "technician_id", appt.TechnicianID, "bay_id", appt.BayID)
	return appt, false, nil
}

// replayIfSeen answers a repeated idempotency key before any validation, so a
// retry gets what happened even if, say, the start time has passed since.
// replayed is false (with a nil error) when the key is new or absent.
func (s *Service) replayIfSeen(ctx context.Context, cmd BookCommand) (appt domain.Appointment, replayed bool, err error) {
	if cmd.IdempotencyKey == "" {
		return domain.Appointment{}, false, nil
	}
	existing, err := s.store.GetAppointmentByIdempotencyKey(ctx, cmd.CustomerID, cmd.IdempotencyKey)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Appointment{}, false, nil
	}
	if err != nil {
		return domain.Appointment{}, false, err
	}
	return s.replay(existing, cmd)
}

func (s *Service) replayStored(ctx context.Context, cmd BookCommand) (domain.Appointment, bool, error) {
	existing, err := s.store.GetAppointmentByIdempotencyKey(ctx, cmd.CustomerID, cmd.IdempotencyKey)
	if err != nil {
		return domain.Appointment{}, false, err
	}
	return s.replay(existing, cmd)
}

// validate checks the request against the stored data and the opening hours
// and returns the dealership, the service type and the slot to book.
func (s *Service) validate(ctx context.Context, cmd BookCommand) (domain.Dealership, domain.ServiceType, domain.Interval, error) {
	dealer, st, err := s.loadAndValidate(ctx, cmd)
	if err != nil {
		s.metrics.BookingOutcome(outcomeOf(err))
		return domain.Dealership{}, domain.ServiceType{}, domain.Interval{}, err
	}
	slot := domain.Interval{Start: cmd.Start.UTC(), End: cmd.Start.UTC().Add(st.Duration)}
	if !dealer.WithinOpeningHours(slot) {
		s.metrics.BookingOutcome("outside_opening_hours")
		return domain.Dealership{}, domain.ServiceType{}, domain.Interval{}, domain.ErrOutsideOpeningHours
	}
	return dealer, st, slot, nil
}

// allocate returns the Pick step for Reserve: the first free qualified
// technician and the first free bay, as a confirmed appointment.
//
// CreatedAt is rounded to whole seconds before it is stored, so the response
// to the booking and every later read return exactly the same value
// (PostgreSQL keeps microseconds, Go's clock has nanoseconds).
func (s *Service) allocate(cmd BookCommand, dealer domain.Dealership, st domain.ServiceType, slot domain.Interval) func(domain.Capacity) (domain.Appointment, error) {
	return func(c domain.Capacity) (domain.Appointment, error) {
		if !c.Offers(st.RequiredSkill) {
			return domain.Appointment{}, domain.ErrServiceNotOffered
		}
		alloc, ok := domain.PickResources(c, st.RequiredSkill, slot)
		if !ok {
			return domain.Appointment{}, &domain.NoCapacityError{Slot: slot}
		}
		return domain.Appointment{
			ID:                 uuid.New(),
			DealershipID:       cmd.DealershipID,
			DealershipTimeZone: dealer.Location.String(),
			CustomerID:         cmd.CustomerID,
			VehicleID:          cmd.VehicleID,
			ServiceTypeID:      st.ID,
			ServiceTypeName:    st.Name,
			TechnicianID:       alloc.Technician.ID,
			TechnicianName:     alloc.Technician.Name,
			BayID:              alloc.Bay.ID,
			BayName:            alloc.Bay.Name,
			Slot:               slot,
			Status:             domain.StatusConfirmed,
			IdempotencyKey:     cmd.IdempotencyKey,
			CreatedAt:          s.now().UTC().Truncate(time.Second),
		}, nil
	}
}

// reservationFailed records the outcome of a failed Reserve and returns the
// error for the caller.
func (s *Service) reservationFailed(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, domain.ErrNoCapacity):
		s.metrics.BookingOutcome("no_capacity")
	case errors.Is(err, domain.ErrServiceNotOffered):
		s.metrics.BookingOutcome("not_offered")
	case errors.Is(err, domain.ErrVehicleAlreadyBooked):
		s.metrics.BookingOutcome("vehicle_already_booked")
	case errors.Is(err, domain.ErrUnavailable):
		s.metrics.BookingOutcome("unavailable")
	case errors.Is(err, domain.ErrConflict):
		// Only a writer that bypasses the dealership lock can cause this.
		// Capacity may still be free, so do not claim "no capacity": ask the
		// client to retry, which its Idempotency-Key makes safe.
		s.metrics.BookingOutcome("conflict")
		s.log.WarnContext(ctx, "booking conflict despite dealership lock", "error", err)
		return fmt.Errorf("%w: %v", domain.ErrUnavailable, err)
	default:
		s.metrics.BookingOutcome("error")
	}
	return err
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
		return domain.Dealership{}, domain.ServiceType{}, named(err, "dealership", cmd.DealershipID)
	}
	st, err := s.store.GetServiceType(ctx, cmd.ServiceTypeID)
	if err != nil {
		return domain.Dealership{}, domain.ServiceType{}, named(err, "service type", cmd.ServiceTypeID)
	}
	v, err := s.store.GetVehicle(ctx, cmd.VehicleID)
	if err != nil {
		return domain.Dealership{}, domain.ServiceType{}, named(err, "vehicle", cmd.VehicleID)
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

// named turns a store's ErrNotFound into a NotFoundError that says what is
// missing; other errors pass through.
func named(err error, entity string, id uuid.UUID) error {
	if errors.Is(err, domain.ErrNotFound) {
		return &domain.NotFoundError{Entity: entity, ID: id}
	}
	return err
}

// AvailabilityResult is the answer to Availability: the bookable start times
// plus what a client needs to show them (the dealership's time zone and the
// length of the service).
type AvailabilityResult struct {
	TimeZone string
	Duration time.Duration
	Starts   []time.Time
}

// Availability lists bookable start times for a service type on a local
// calendar date at a dealership.
func (s *Service) Availability(ctx context.Context, dealershipID, serviceTypeID uuid.UUID, date time.Time) (AvailabilityResult, error) {
	dealer, err := s.store.GetDealership(ctx, dealershipID)
	if err != nil {
		return AvailabilityResult{}, named(err, "dealership", dealershipID)
	}
	st, err := s.store.GetServiceType(ctx, serviceTypeID)
	if err != nil {
		return AvailabilityResult{}, named(err, "service type", serviceTypeID)
	}
	y, m, d := date.Date()
	window := dealer.DayWindow(y, m, d)
	capacity, err := s.store.LoadCapacity(ctx, dealer.ID, window)
	if err != nil {
		return AvailabilityResult{}, err
	}
	return AvailabilityResult{
		TimeZone: dealer.Location.String(),
		Duration: st.Duration,
		Starts:   domain.AvailableStarts(dealer, y, m, d, st, capacity, s.slotStep, s.now()),
	}, nil
}

// Get returns one appointment.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (domain.Appointment, error) {
	a, err := s.store.GetAppointment(ctx, id)
	return a, named(err, "appointment", id)
}

// Cancel cancels a confirmed appointment that has not started yet and frees
// its resources. Once work has started, the day's record must stay as it was.
func (s *Service) Cancel(ctx context.Context, id uuid.UUID) (domain.Appointment, error) {
	current, err := s.store.GetAppointment(ctx, id)
	if err != nil {
		return domain.Appointment{}, named(err, "appointment", id)
	}
	if current.Status == domain.StatusConfirmed && !current.Slot.Start.After(s.now()) {
		return domain.Appointment{}, domain.ErrAppointmentStarted
	}
	a, err := s.store.CancelAppointment(ctx, id)
	if err == nil {
		s.log.InfoContext(ctx, "appointment cancelled", "appointment_id", id)
	}
	return a, named(err, "appointment", id)
}
