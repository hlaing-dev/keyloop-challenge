package booking

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Read-only use cases: what a client needs to make a booking without knowing
// IDs in advance (dealerships, service types, the customer's vehicles), and
// what a service desk needs to replace a paper diary (the day schedule).

// Dealerships lists every dealership with its time zone and opening hours.
func (s *Service) Dealerships(ctx context.Context) ([]domain.Dealership, error) {
	return s.store.ListDealerships(ctx)
}

// ServiceTypes lists every bookable service type.
func (s *Service) ServiceTypes(ctx context.Context) ([]domain.ServiceType, error) {
	return s.store.ListServiceTypes(ctx)
}

// CustomerVehicles lists a customer's vehicles. An unknown customer is
// domain.ErrNotFound, not an empty list.
func (s *Service) CustomerVehicles(ctx context.Context, customerID uuid.UUID) ([]domain.Vehicle, error) {
	if _, err := s.store.GetCustomer(ctx, customerID); err != nil {
		return nil, named(err, "customer", customerID)
	}
	return s.store.ListVehicles(ctx, customerID)
}

// MaxPageSize bounds a page of a customer's appointments.
const MaxPageSize = 100

// CustomerAppointments returns one page of a customer's appointments, all
// statuses, by start time. next is the cursor for the following page, nil on
// the last page.
func (s *Service) CustomerAppointments(ctx context.Context, customerID uuid.UUID, after *AppointmentCursor, limit int) (page []domain.Appointment, next *AppointmentCursor, err error) {
	if _, err := s.store.GetCustomer(ctx, customerID); err != nil {
		return nil, nil, named(err, "customer", customerID)
	}
	limit = min(max(limit, 1), MaxPageSize)
	page, err = s.store.ListCustomerAppointments(ctx, customerID, after, limit+1) // one extra says whether more exist
	if err != nil {
		return nil, nil, err
	}
	if len(page) > limit {
		page = page[:limit]
		last := page[limit-1]
		next = &AppointmentCursor{Start: last.Slot.Start, ID: last.ID}
	}
	return page, next, nil
}

// DaySchedule is one dealership's appointments on a local calendar date.
type DaySchedule struct {
	TimeZone     string
	Appointments []domain.Appointment
}

// DaySchedule lists a dealership's appointments on a local calendar date (the
// dealership's own day, not the UTC day), optionally only those with status.
// A day at one dealership holds tens of appointments, so it is not paginated.
func (s *Service) DaySchedule(ctx context.Context, dealershipID uuid.UUID, date time.Time, status string) (DaySchedule, error) {
	dealer, err := s.store.GetDealership(ctx, dealershipID)
	if err != nil {
		return DaySchedule{}, named(err, "dealership", dealershipID)
	}
	y, m, d := date.Date()
	day := dealer.LocalDay(y, m, d)
	appts, err := s.store.ListAppointments(ctx, AppointmentFilter{DealershipID: dealershipID, Overlapping: day, Status: status})
	if err != nil {
		return DaySchedule{}, err
	}
	return DaySchedule{TimeZone: dealer.Location.String(), Appointments: appts}, nil
}
