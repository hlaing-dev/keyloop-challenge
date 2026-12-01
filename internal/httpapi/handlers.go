package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// maxBodyBytes bounds request bodies; a booking is a few hundred bytes.
const maxBodyBytes = 16 << 10

// readyTimeout bounds the readiness probe's database ping.
const readyTimeout = 2 * time.Second

func (s *Server) book(w http.ResponseWriter, r *http.Request) {
	var req bookRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_json", "request body must be a JSON object with the documented fields")
		return
	}
	cmd, errs := req.toCommand(r.Header.Get("Idempotency-Key"))
	if len(errs) > 0 {
		s.writeValidation(w, r, errs)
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
	s.writeJSON(w, r, http.StatusCreated, newAppointmentResponse(appt))
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	id, ok := s.appointmentID(w, r)
	if !ok {
		return
	}
	a, err := s.svc.Get(r.Context(), id)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, newAppointmentResponse(a))
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	id, ok := s.appointmentID(w, r)
	if !ok {
		return
	}
	a, err := s.svc.Cancel(r.Context(), id)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, newAppointmentResponse(a))
}

func (s *Server) availability(w http.ResponseWriter, r *http.Request) {
	q, errs := parseAvailabilityQuery(r.PathValue("id"), r.URL.Query())
	if len(errs) > 0 {
		s.writeValidation(w, r, errs)
		return
	}
	slots, err := s.svc.Availability(r.Context(), q.DealershipID, q.ServiceTypeID, q.Date)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, newAvailabilityResponse(q, slots))
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		s.writeError(w, r, http.StatusServiceUnavailable, "not_ready", "database unreachable")
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{"status": "ready"})
}

// appointmentID parses the {id} path value, writing a 400 if it is not a UUID.
func (s *Server) appointmentID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		s.writeValidation(w, r, fieldErrors{"id": "must be a UUID"})
		return uuid.Nil, false
	}
	return id, true
}
