package booking

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Ports: what the use cases need from the outside world. They are defined
// here, by their consumer; store/postgres and store/memory implement Store,
// httpapi.Metrics implements Metrics.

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
	// ListAppointments returns the appointments matching f, ordered by start
	// time, then technician name.
	ListAppointments(ctx context.Context, f AppointmentFilter) ([]domain.Appointment, error)
	// ListCustomerAppointments returns up to limit of the customer's
	// appointments after the cursor (nil: from the start), ordered by start
	// time, then ID.
	ListCustomerAppointments(ctx context.Context, customerID uuid.UUID, after *AppointmentCursor, limit int) ([]domain.Appointment, error)
	// Reference data, ordered by name (vehicles by make and model).
	ListDealerships(ctx context.Context) ([]domain.Dealership, error)
	ListServiceTypes(ctx context.Context) ([]domain.ServiceType, error)
	GetCustomer(ctx context.Context, id uuid.UUID) (domain.Customer, error)
	ListVehicles(ctx context.Context, customerID uuid.UUID) ([]domain.Vehicle, error)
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

// AppointmentFilter selects appointments. Zero fields do not filter.
type AppointmentFilter struct {
	DealershipID uuid.UUID
	Overlapping  domain.Interval // appointments whose slot overlaps this window
	Status       string          // domain.StatusConfirmed or domain.StatusCancelled
}

// AppointmentCursor is a position in a list ordered by (start time, ID): the
// last item of the previous page. Keyset paging stays fast however long the
// list grows, unlike offsets.
type AppointmentCursor struct {
	Start time.Time
	ID    uuid.UUID
}

// Metrics is the narrow observability port the service reports into.
type Metrics interface {
	BookingOutcome(outcome string)
}

type noopMetrics struct{}

func (noopMetrics) BookingOutcome(string) {}
