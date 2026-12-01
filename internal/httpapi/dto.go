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

// fieldProblem points at one invalid input by where it was sent, following
// RFC 9457: a JSON Pointer into the body, a path or query parameter, or a
// header.
type fieldProblem struct {
	Pointer   string `json:"pointer,omitempty"`
	Parameter string `json:"parameter,omitempty"`
	Header    string `json:"header,omitempty"`
	Detail    string `json:"detail"`
}

// fieldErrors collects every validation problem, so a client gets all of
// them in one response.
type fieldErrors []fieldProblem

func (f *fieldErrors) body(name, detail string) {
	*f = append(*f, fieldProblem{Pointer: "#/" + name, Detail: detail})
}
func (f *fieldErrors) param(name, detail string) {
	*f = append(*f, fieldProblem{Parameter: name, Detail: detail})
}
func (f *fieldErrors) header(name, detail string) {
	*f = append(*f, fieldProblem{Header: name, Detail: detail})
}

func (f *fieldErrors) bodyUUID(name, v string) uuid.UUID {
	id, err := uuid.Parse(v)
	if err != nil {
		f.body(name, "must be a UUID")
	}
	return id
}

func (f *fieldErrors) paramUUID(name, v string) uuid.UUID {
	id, err := uuid.Parse(v)
	if err != nil {
		f.param(name, "must be a UUID")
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
	var errs fieldErrors
	cmd := booking.BookCommand{
		DealershipID:   errs.bodyUUID("dealership_id", req.DealershipID),
		CustomerID:     errs.bodyUUID("customer_id", req.CustomerID),
		VehicleID:      errs.bodyUUID("vehicle_id", req.VehicleID),
		ServiceTypeID:  errs.bodyUUID("service_type_id", req.ServiceTypeID),
		IdempotencyKey: idempotencyKey,
	}
	start, err := time.Parse(time.RFC3339, req.StartTime)
	switch {
	case err != nil:
		errs.body("start_time", "must be RFC 3339, e.g. 2026-12-07T10:00:00Z")
	case start.Second() != 0 || start.Nanosecond() != 0:
		errs.body("start_time", "must be a whole minute (no seconds), e.g. 2026-12-07T10:00:00Z")
	}
	cmd.Start = start
	if len(idempotencyKey) > maxIdempotencyKeyLen {
		errs.header("Idempotency-Key", "must be at most 128 characters")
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
	var errs fieldErrors
	out := availabilityQuery{
		DealershipID:  errs.paramUUID("id", dealershipID),
		ServiceTypeID: errs.paramUUID("service_type_id", q.Get("service_type_id")),
		DateText:      q.Get("date"),
	}
	date, err := time.Parse(time.DateOnly, out.DateText)
	if err != nil {
		errs.param("date", "must be YYYY-MM-DD")
	}
	out.Date = date
	return out, errs
}

// appointmentResponse is the one representation of an appointment: booking,
// reading and cancelling return exactly this.
type appointmentResponse struct {
	ID          uuid.UUID           `json:"id"`
	Status      string              `json:"status"`
	Dealership  dealershipResponse  `json:"dealership"`
	CustomerID  uuid.UUID           `json:"customer_id"`
	VehicleID   uuid.UUID           `json:"vehicle_id"`
	ServiceType serviceTypeResponse `json:"service_type"`
	Technician  resourceResponse    `json:"technician"`
	ServiceBay  resourceResponse    `json:"service_bay"`
	StartTime   time.Time           `json:"start_time"`
	EndTime     time.Time           `json:"end_time"`
	CreatedAt   time.Time           `json:"created_at"`
}

// dealershipResponse carries the time zone so a client can show local times.
type dealershipResponse struct {
	ID       uuid.UUID `json:"id"`
	TimeZone string    `json:"time_zone"`
}

type serviceTypeResponse struct {
	ID              uuid.UUID `json:"id"`
	Name            string    `json:"name"`
	DurationMinutes int       `json:"duration_minutes"`
}

type resourceResponse struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

func newAppointmentResponse(a domain.Appointment) appointmentResponse {
	return appointmentResponse{
		ID:         a.ID,
		Status:     a.Status,
		Dealership: dealershipResponse{ID: a.DealershipID, TimeZone: a.DealershipTimeZone},
		CustomerID: a.CustomerID,
		VehicleID:  a.VehicleID,
		ServiceType: serviceTypeResponse{
			ID: a.ServiceTypeID, Name: a.ServiceTypeName,
			DurationMinutes: int(a.Slot.End.Sub(a.Slot.Start) / time.Minute),
		},
		Technician: resourceResponse{a.TechnicianID, a.TechnicianName},
		ServiceBay: resourceResponse{a.BayID, a.BayName},
		StartTime:  a.Slot.Start.UTC(),
		EndTime:    a.Slot.End.UTC(),
		CreatedAt:  a.CreatedAt.UTC(),
	}
}

type availabilityResponse struct {
	DealershipID    uuid.UUID   `json:"dealership_id"`
	TimeZone        string      `json:"time_zone"`
	ServiceTypeID   uuid.UUID   `json:"service_type_id"`
	DurationMinutes int         `json:"duration_minutes"`
	Date            string      `json:"date"`
	Slots           []time.Time `json:"available_start_times"`
}

func newAvailabilityResponse(q availabilityQuery, res booking.AvailabilityResult) availabilityResponse {
	out := make([]time.Time, len(res.Starts)) // never null in JSON
	for i, t := range res.Starts {
		out[i] = t.UTC()
	}
	return availabilityResponse{
		DealershipID: q.DealershipID, TimeZone: res.TimeZone,
		ServiceTypeID: q.ServiceTypeID, DurationMinutes: int(res.Duration / time.Minute),
		Date: q.DateText, Slots: out,
	}
}

// Lists are wrapped in an object (not a bare array) so fields can be added
// later without breaking clients.

type dealershipSummary struct {
	ID       uuid.UUID `json:"id"`
	Name     string    `json:"name"`
	TimeZone string    `json:"time_zone"`
	OpensAt  string    `json:"opens_at"`
	ClosesAt string    `json:"closes_at"`
}

type dealershipsResponse struct {
	Dealerships []dealershipSummary `json:"dealerships"`
}

func newDealershipsResponse(ds []domain.Dealership) dealershipsResponse {
	out := make([]dealershipSummary, len(ds))
	for i, d := range ds {
		out[i] = dealershipSummary{ID: d.ID, Name: d.Name, TimeZone: d.Location.String(), OpensAt: d.Opens.String(), ClosesAt: d.Closes.String()}
	}
	return dealershipsResponse{Dealerships: out}
}

type serviceTypeSummary struct {
	ID              uuid.UUID `json:"id"`
	Name            string    `json:"name"`
	DurationMinutes int       `json:"duration_minutes"`
	RequiredSkill   string    `json:"required_skill"`
}

type serviceTypesResponse struct {
	ServiceTypes []serviceTypeSummary `json:"service_types"`
}

func newServiceTypesResponse(sts []domain.ServiceType) serviceTypesResponse {
	out := make([]serviceTypeSummary, len(sts))
	for i, st := range sts {
		out[i] = serviceTypeSummary{ID: st.ID, Name: st.Name, DurationMinutes: int(st.Duration / time.Minute), RequiredSkill: st.RequiredSkill}
	}
	return serviceTypesResponse{ServiceTypes: out}
}

type vehicleSummary struct {
	ID    uuid.UUID `json:"id"`
	VIN   string    `json:"vin"`
	Make  string    `json:"make"`
	Model string    `json:"model"`
}

type vehiclesResponse struct {
	CustomerID uuid.UUID        `json:"customer_id"`
	Vehicles   []vehicleSummary `json:"vehicles"`
}

func newVehiclesResponse(customerID uuid.UUID, vs []domain.Vehicle) vehiclesResponse {
	out := make([]vehicleSummary, len(vs))
	for i, v := range vs {
		out[i] = vehicleSummary{ID: v.ID, VIN: v.VIN, Make: v.Make, Model: v.Model}
	}
	return vehiclesResponse{CustomerID: customerID, Vehicles: out}
}

func newAppointmentList(as []domain.Appointment) []appointmentResponse {
	out := make([]appointmentResponse, len(as))
	for i, a := range as {
		out[i] = newAppointmentResponse(a)
	}
	return out
}

type customerAppointmentsResponse struct {
	CustomerID   uuid.UUID             `json:"customer_id"`
	Appointments []appointmentResponse `json:"appointments"`
}

// dayScheduleQuery is the input of GET /v1/dealerships/{id}/appointments.
type dayScheduleQuery struct {
	DealershipID uuid.UUID
	Date         time.Time
	DateText     string
	Status       string
}

func parseDayScheduleQuery(dealershipID string, q url.Values) (dayScheduleQuery, fieldErrors) {
	var errs fieldErrors
	out := dayScheduleQuery{DealershipID: errs.paramUUID("id", dealershipID), DateText: q.Get("date"), Status: q.Get("status")}
	date, err := time.Parse(time.DateOnly, out.DateText)
	if err != nil {
		errs.param("date", "must be YYYY-MM-DD")
	}
	out.Date = date
	if out.Status != "" && out.Status != domain.StatusConfirmed && out.Status != domain.StatusCancelled {
		errs.param("status", "must be confirmed or cancelled")
	}
	return out, errs
}

type dayScheduleResponse struct {
	DealershipID uuid.UUID             `json:"dealership_id"`
	TimeZone     string                `json:"time_zone"`
	Date         string                `json:"date"`
	Appointments []appointmentResponse `json:"appointments"`
}
