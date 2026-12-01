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

// CustomerAppointments lists a customer's appointments, all statuses, by
// start time.
func (s *Service) CustomerAppointments(ctx context.Context, customerID uuid.UUID) ([]domain.Appointment, error) {
	if _, err := s.store.GetCustomer(ctx, customerID); err != nil {
		return nil, named(err, "customer", customerID)
	}
	return s.store.ListAppointments(ctx, AppointmentFilter{CustomerID: customerID})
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
