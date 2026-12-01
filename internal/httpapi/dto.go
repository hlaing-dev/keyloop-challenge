package httpapi

import (
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Wire types. The domain package has no JSON tags; this file is the only
// place that decides what the API looks like.

// maxIdempotencyKeyLen bounds the Idempotency-Key header.
const maxIdempotencyKeyLen = 128

// fieldErrors collects validation problems by field name, so a client gets
// every problem in one response.
type fieldErrors map[string]string

func (f fieldErrors) uuid(field, v string) uuid.UUID {
	id, err := uuid.Parse(v)
	if err != nil {
		f[field] = "must be a UUID"
	}
	return id
}

// bookRequest is the body of POST /v1/appointments.
type bookRequest struct {
	DealershipID  string `json:"dealership_id"`
	CustomerID    string `json:"customer_id"`
	VehicleID     string `json:"vehicle_id"`
	ServiceTypeID string `json:"service_type_id"`
	StartTime     string `json:"start_time"`
}

// toCommand validates the request and builds the use-case input. Start times
// must be whole minutes: seconds would fragment capacity, and sub-second
// precision would not survive a round trip through PostgreSQL, which would
// make an honest idempotent retry look like a different request.
func (req bookRequest) toCommand(idempotencyKey string) (booking.BookCommand, fieldErrors) {
	errs := fieldErrors{}
	cmd := booking.BookCommand{
		DealershipID:   errs.uuid("dealership_id", req.DealershipID),
		CustomerID:     errs.uuid("customer_id", req.CustomerID),
		VehicleID:      errs.uuid("vehicle_id", req.VehicleID),
		ServiceTypeID:  errs.uuid("service_type_id", req.ServiceTypeID),
		IdempotencyKey: idempotencyKey,
	}
	start, err := time.Parse(time.RFC3339, req.StartTime)
	switch {
	case err != nil:
		errs["start_time"] = "must be RFC 3339, e.g. 2026-12-07T10:00:00Z"
	case start.Second() != 0 || start.Nanosecond() != 0:
		errs["start_time"] = "must be a whole minute (no seconds), e.g. 2026-12-07T10:00:00Z"
	}
	cmd.Start = start
	if len(idempotencyKey) > maxIdempotencyKeyLen {
		errs["Idempotency-Key"] = "must be at most 128 characters"
	}
	return cmd, errs
}

// availabilityQuery is the input of GET /v1/dealerships/{id}/availability.
type availabilityQuery struct {
	DealershipID  uuid.UUID
	ServiceTypeID uuid.UUID
	Date          time.Time
	DateText      string // echoed back exactly as sent
}

func parseAvailabilityQuery(dealershipID string, q url.Values) (availabilityQuery, fieldErrors) {
	errs := fieldErrors{}
	out := availabilityQuery{
		DealershipID:  errs.uuid("id", dealershipID),
		ServiceTypeID: errs.uuid("service_type_id", q.Get("service_type_id")),
		DateText:      q.Get("date"),
	}
	date, err := time.Parse(time.DateOnly, out.DateText)
	if err != nil {
		errs["date"] = "must be YYYY-MM-DD"
	}
	out.Date = date
	return out, errs
}

type appointmentResponse struct {
	ID            uuid.UUID        `json:"id"`
	Status        string           `json:"status"`
	DealershipID  uuid.UUID        `json:"dealership_id"`
	CustomerID    uuid.UUID        `json:"customer_id"`
	VehicleID     uuid.UUID        `json:"vehicle_id"`
	ServiceTypeID uuid.UUID        `json:"service_type_id"`
	Technician    resourceResponse `json:"technician"`
	ServiceBay    resourceResponse `json:"service_bay"`
	StartTime     time.Time        `json:"start_time"`
	EndTime       time.Time        `json:"end_time"`
	CreatedAt     time.Time        `json:"created_at"`
}

type resourceResponse struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

func newAppointmentResponse(a domain.Appointment) appointmentResponse {
	return appointmentResponse{
		ID: a.ID, Status: a.Status, DealershipID: a.DealershipID, CustomerID: a.CustomerID,
		VehicleID: a.VehicleID, ServiceTypeID: a.ServiceTypeID,
		Technician: resourceResponse{a.TechnicianID, a.TechnicianName},
		ServiceBay: resourceResponse{a.BayID, a.BayName},
		StartTime:  a.Slot.Start.UTC(), EndTime: a.Slot.End.UTC(), CreatedAt: a.CreatedAt.UTC(),
	}
}

type availabilityResponse struct {
	DealershipID  uuid.UUID   `json:"dealership_id"`
	ServiceTypeID uuid.UUID   `json:"service_type_id"`
	Date          string      `json:"date"`
	Slots         []time.Time `json:"available_start_times"`
}

func newAvailabilityResponse(q availabilityQuery, slots []time.Time) availabilityResponse {
	out := make([]time.Time, len(slots)) // never null in JSON
	for i, t := range slots {
		out[i] = t.UTC()
	}
	return availabilityResponse{DealershipID: q.DealershipID, ServiceTypeID: q.ServiceTypeID, Date: q.DateText, Slots: out}
}
