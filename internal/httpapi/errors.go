package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// Every error response has the same shape:
// {"error":{"code":"no_capacity","message":"…","fields":{…}}}.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"`
}

// domainErrors maps business errors to HTTP. 409: valid request that
// conflicts with current state (may succeed later or at another time).
// 422: well-formed request that can never succeed as written.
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
}

// statusClientClosedRequest is the de-facto status (from nginx) for a client
// that disconnected before the response. Nobody reads the body; it keeps the
// access log and metrics honest instead of counting a 500.
const statusClientClosedRequest = 499

// writeDomainError maps an error from the use cases to a response. Busy or
// timed-out work becomes 503 with Retry-After; a client that went away is
// logged as such, not as a server error; unknown errors become a generic 500,
// and the detail goes to the log only.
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
		s.writeError(w, r, http.StatusServiceUnavailable, "temporarily_unavailable", domain.ErrUnavailable.Error())
		return
	}
	for _, m := range domainErrors {
		if errors.Is(err, m.target) {
			s.writeError(w, r, m.status, m.code, err.Error())
			return
		}
	}
	s.log.ErrorContext(r.Context(), "unhandled error", "error", err)
	s.writeError(w, r, http.StatusInternalServerError, "internal", "internal server error")
}

func (s *Server) writeValidation(w http.ResponseWriter, r *http.Request, fields fieldErrors) {
	s.writeJSON(w, r, http.StatusBadRequest, errorBody{Error: errorDetail{
		Code: "validation_failed", Message: "invalid request", Fields: fields,
	}})
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	s.writeJSON(w, r, status, errorBody{Error: errorDetail{Code: code, Message: msg}})
}

// writeJSON writes v with the given status. The status is already sent when
// encoding fails, so the failure can only be logged (usually a client that
// went away).
func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log.WarnContext(r.Context(), "writing response failed", "error", err)
	}
}
