package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Errors follow RFC 9457 (Problem Details for HTTP APIs), served as
// application/problem+json. "type" links to the documentation of each code in
// docs/errors.md; "code" is a stable value clients can switch on; "detail"
// explains this occurrence; "request_id" matches the server log.

// problemTypeBase is where each error code is documented.
const problemTypeBase = "https://github.com/hlaing-dev/keyloop-challenge/blob/main/docs/errors.md#"

type problem struct {
	Type      string         `json:"type"`
	Title     string         `json:"title"`
	Status    int            `json:"status"`
	Detail    string         `json:"detail,omitempty"`
	Code      string         `json:"code"`
	Errors    []fieldProblem `json:"errors,omitempty"`
	RequestID string         `json:"request_id,omitempty"`

	// Extension for vehicle_already_booked: the appointment that blocks it.
	ConflictingAppointmentID *uuid.UUID `json:"conflicting_appointment_id,omitempty"`
}

var titles = map[string]string{
	"invalid_json":                  "Invalid JSON body",
	"unsupported_media_type":        "Unsupported media type",
	"payload_too_large":             "Payload too large",
	"validation_failed":             "Invalid request",
	"not_found":                     "Not found",
	"method_not_allowed":            "Method not allowed",
	"no_capacity":                   "No capacity",
	"vehicle_already_booked":        "Vehicle already booked",
	"already_cancelled":             "Already cancelled",
	"outside_opening_hours":         "Outside opening hours",
	"start_in_past":                 "Start time in the past",
	"vehicle_not_owned_by_customer": "Vehicle not owned by customer",
	"idempotency_key_reused":        "Idempotency key reused",
	"appointment_started":           "Appointment already started",
	"service_not_offered":           "Service not offered here",
	"temporarily_unavailable":       "Temporarily unavailable",
	"not_ready":                     "Not ready",
	"internal":                      "Internal error",
}

// domainErrors maps business errors to HTTP. 409: a valid request that
// conflicts with current state (may succeed later or at another time).
// 422: a well-formed request that can never succeed as written.
var domainErrors = []struct {
	target error
	status int
	code   string
}{
	{domain.ErrNotFound, http.StatusNotFound, "not_found"},
	{domain.ErrNoCapacity, http.StatusConflict, "no_capacity"},
	{domain.ErrAlreadyCancelled, http.StatusConflict, "already_cancelled"},
	{domain.ErrVehicleAlreadyBooked, http.StatusConflict, "vehicle_already_booked"},
	{domain.ErrOutsideOpeningHours, http.StatusUnprocessableEntity, "outside_opening_hours"},
	{domain.ErrStartInPast, http.StatusUnprocessableEntity, "start_in_past"},
	{domain.ErrVehicleNotOwned, http.StatusUnprocessableEntity, "vehicle_not_owned_by_customer"},
	{domain.ErrIdempotencyMismatch, http.StatusUnprocessableEntity, "idempotency_key_reused"},
	{domain.ErrAppointmentStarted, http.StatusUnprocessableEntity, "appointment_started"},
	{domain.ErrServiceNotOffered, http.StatusUnprocessableEntity, "service_not_offered"},
}

// statusClientClosedRequest is the de-facto status (from nginx) for a client
// that disconnected before the response. Nobody reads the body; it keeps the
// access log and metrics honest instead of counting a 500.
const statusClientClosedRequest = 499

// writeDomainError maps an error from the use cases to a problem response.
// Busy or timed-out work becomes 503 with Retry-After; a client that went
// away is logged as such, not as a server error; unknown errors become a
// generic 500, and the detail goes to the log only.
func (s *Server) writeDomainError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(r.Context().Err(), context.Canceled) {
		// The client disconnected; whatever the error says (pgx may report a
		// cancelled query as 57014), the cause is not the server.
		s.log.InfoContext(r.Context(), "client closed request", "error", err)
		w.WriteHeader(statusClientClosedRequest)
		return
	}
	if errors.Is(err, domain.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		w.Header().Set("Retry-After", "1")
		s.writeProblem(w, r, http.StatusServiceUnavailable, "temporarily_unavailable",
			"The service is busy or a database operation timed out. Retry after 1 second; repeating a booking with the same Idempotency-Key is safe.", nil)
		return
	}
	for _, m := range domainErrors {
		if !errors.Is(err, m.target) {
			continue
		}
		s.writeProblem(w, r, m.status, m.code, sentence(detailOf(err, m.target)), func(p *problem) {
			var booked *domain.VehicleBookedError
			if errors.As(err, &booked) {
				p.ConflictingAppointmentID = &booked.AppointmentID
			}
		})
		return
	}
	s.log.ErrorContext(r.Context(), "unhandled error", "error", err)
	s.writeProblem(w, r, http.StatusInternalServerError, "internal",
		"An unexpected error occurred. Quote the request_id when you report it.", nil)
}

// detailOf prefers the message of a typed error (it names the entity or the
// slot) over the generic sentinel. Wrapped context such as "dealership: " is
// never shown to clients.
func detailOf(err, sentinel error) string {
	var (
		nf     *domain.NotFoundError
		noCap  *domain.NoCapacityError
		booked *domain.VehicleBookedError
	)
	switch {
	case errors.As(err, &nf):
		return nf.Error()
	case errors.As(err, &noCap):
		return noCap.Error()
	case errors.As(err, &booked):
		return booked.Error()
	default:
		return sentinel.Error()
	}
}

// sentence capitalises the first letter and ends with a full stop.
func sentence(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

func (s *Server) writeValidation(w http.ResponseWriter, r *http.Request, errs fieldErrors) {
	detail := "1 input is invalid."
	if len(errs) != 1 {
		detail = strconv.Itoa(len(errs)) + " inputs are invalid."
	}
	s.writeProblem(w, r, http.StatusBadRequest, "validation_failed", detail, func(p *problem) { p.Errors = errs })
}

// writeProblem writes an RFC 9457 problem. extra may add extension members.
func (s *Server) writeProblem(w http.ResponseWriter, r *http.Request, status int, code, detail string, extra func(*problem)) {
	p := problem{
		Type:      problemTypeBase + code,
		Title:     titles[code],
		Status:    status,
		Detail:    detail,
		Code:      code,
		RequestID: RequestID(r.Context()),
	}
	if extra != nil {
		extra(&p)
	}
	s.write(w, r, status, "application/problem+json", p)
}

func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	s.write(w, r, status, "application/json", v)
}

// write sends v with the given status. The status is already sent when
// encoding fails, so the failure can only be logged (usually a client that
// went away).
func (s *Server) write(w http.ResponseWriter, r *http.Request, status int, contentType string, v any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log.WarnContext(r.Context(), "writing response failed", "error", err)
	}
}
