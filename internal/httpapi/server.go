// Package httpapi exposes the booking use cases as a JSON REST API.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Pinger reports database readiness.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Server wires routes to the booking service.
type Server struct {
	svc     *booking.Service
	db      Pinger
	log     *slog.Logger
	metrics *Metrics
}

// New builds the HTTP handler with middleware applied.
func New(svc *booking.Service, db Pinger, log *slog.Logger, metrics *Metrics) http.Handler {
	s := &Server{svc: svc, db: db, log: log, metrics: metrics}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/dealerships/{id}/availability", s.availability)
	mux.HandleFunc("POST /v1/appointments", s.book)
	mux.HandleFunc("GET /v1/appointments/{id}", s.get)
	mux.HandleFunc("POST /v1/appointments/{id}/cancel", s.cancel)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.Handle("GET /metrics", metrics.Handler())
	return s.middleware(mux)
}

// ---- DTOs ----

type bookRequest struct {
	DealershipID  string `json:"dealership_id"`
	CustomerID    string `json:"customer_id"`
	VehicleID     string `json:"vehicle_id"`
	ServiceTypeID string `json:"service_type_id"`
	StartTime     string `json:"start_time"`
}

type appointmentResponse struct {
	ID            uuid.UUID   `json:"id"`
	Status        string      `json:"status"`
	DealershipID  uuid.UUID   `json:"dealership_id"`
	CustomerID    uuid.UUID   `json:"customer_id"`
	VehicleID     uuid.UUID   `json:"vehicle_id"`
	ServiceTypeID uuid.UUID   `json:"service_type_id"`
	Technician    resourceDTO `json:"technician"`
	ServiceBay    resourceDTO `json:"service_bay"`
	StartTime     time.Time   `json:"start_time"`
	EndTime       time.Time   `json:"end_time"`
	CreatedAt     time.Time   `json:"created_at"`
}

type resourceDTO struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

func toResponse(a domain.Appointment) appointmentResponse {
	return appointmentResponse{
		ID: a.ID, Status: a.Status, DealershipID: a.DealershipID, CustomerID: a.CustomerID,
		VehicleID: a.VehicleID, ServiceTypeID: a.ServiceTypeID,
		Technician: resourceDTO{a.TechnicianID, a.TechnicianName},
		ServiceBay: resourceDTO{a.BayID, a.BayName},
		StartTime:  a.Slot.Start.UTC(), EndTime: a.Slot.End.UTC(), CreatedAt: a.CreatedAt.UTC(),
	}
}

type availabilityResponse struct {
	DealershipID  uuid.UUID   `json:"dealership_id"`
	ServiceTypeID uuid.UUID   `json:"service_type_id"`
	Date          string      `json:"date"`
	Slots         []time.Time `json:"available_start_times"`
}

// ---- handlers ----

const maxBodyBytes = 16 << 10

func (s *Server) book(w http.ResponseWriter, r *http.Request) {
	var req bookRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object with the documented fields")
		return
	}
	var (
		cmd  booking.BookCommand
		errs = map[string]string{}
	)
	cmd.DealershipID = parseUUID(req.DealershipID, "dealership_id", errs)
	cmd.CustomerID = parseUUID(req.CustomerID, "customer_id", errs)
	cmd.VehicleID = parseUUID(req.VehicleID, "vehicle_id", errs)
	cmd.ServiceTypeID = parseUUID(req.ServiceTypeID, "service_type_id", errs)
	start, err := time.Parse(time.RFC3339, req.StartTime)
	if err != nil {
		errs["start_time"] = "must be RFC 3339, e.g. 2026-12-07T10:00:00Z"
	}
	cmd.Start = start
	if key := r.Header.Get("Idempotency-Key"); key != "" {
		if len(key) > 128 {
			errs["Idempotency-Key"] = "must be at most 128 characters"
		}
		cmd.IdempotencyKey = key
	}
	if len(errs) > 0 {
		writeJSON(w, http.StatusBadRequest, errorBody{Error: errorDetail{Code: "validation_failed", Message: "invalid request", Fields: errs}})
		return
	}

	appt, replayed, err := s.svc.Book(r.Context(), cmd)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/appointments/"+appt.ID.String())
	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	writeJSON(w, http.StatusCreated, toResponse(appt))
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "id must be a UUID")
		return
	}
	a, err := s.svc.Get(r.Context(), id)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toResponse(a))
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "id must be a UUID")
		return
	}
	a, err := s.svc.Cancel(r.Context(), id)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toResponse(a))
}

func (s *Server) availability(w http.ResponseWriter, r *http.Request) {
	errs := map[string]string{}
	dealershipID := parseUUID(r.PathValue("id"), "id", errs)
	serviceTypeID := parseUUID(r.URL.Query().Get("service_type_id"), "service_type_id", errs)
	dateStr := r.URL.Query().Get("date")
	date, err := time.Parse(time.DateOnly, dateStr)
	if err != nil {
		errs["date"] = "must be YYYY-MM-DD"
	}
	if len(errs) > 0 {
		writeJSON(w, http.StatusBadRequest, errorBody{Error: errorDetail{Code: "validation_failed", Message: "invalid request", Fields: errs}})
		return
	}
	slots, err := s.svc.Availability(r.Context(), dealershipID, serviceTypeID, date)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	for i := range slots {
		slots[i] = slots[i].UTC()
	}
	if slots == nil {
		slots = []time.Time{}
	}
	writeJSON(w, http.StatusOK, availabilityResponse{
		DealershipID: dealershipID, ServiceTypeID: serviceTypeID, Date: dateStr, Slots: slots,
	})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "database unreachable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func parseUUID(v, field string, errs map[string]string) uuid.UUID {
	id, err := uuid.Parse(v)
	if err != nil {
		errs[field] = "must be a UUID"
	}
	return id
}

// ---- errors ----

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"`
}

// writeDomainError maps domain errors to HTTP. Unknown errors become 500
// with a generic message; details go to the log, not to the client.
func (s *Server) writeDomainError(w http.ResponseWriter, r *http.Request, err error) {
	type mapping struct {
		target error
		status int
		code   string
	}
	if errors.Is(err, domain.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "dealership_busy", domain.ErrUnavailable.Error())
		return
	}
	for _, m := range []mapping{
		{domain.ErrNotFound, http.StatusNotFound, "not_found"},
		{domain.ErrNoCapacity, http.StatusConflict, "no_capacity"},
		{domain.ErrAlreadyCancelled, http.StatusConflict, "already_cancelled"},
		{domain.ErrVehicleAlreadyBooked, http.StatusConflict, "vehicle_already_booked"},
		{domain.ErrOutsideOpeningHours, http.StatusUnprocessableEntity, "outside_opening_hours"},
		{domain.ErrStartInPast, http.StatusUnprocessableEntity, "start_in_past"},
		{domain.ErrVehicleNotOwned, http.StatusUnprocessableEntity, "vehicle_not_owned_by_customer"},
		{domain.ErrIdempotencyMismatch, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	} {
		if errors.Is(err, m.target) {
			writeError(w, m.status, m.code, err.Error())
			return
		}
	}
	s.log.ErrorContext(r.Context(), "unhandled error", "error", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal server error")
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody{Error: errorDetail{Code: code, Message: msg}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
