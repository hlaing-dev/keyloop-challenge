package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
		detail := "The request body must be a JSON object with the documented fields: " + err.Error() + "."
		if errors.Is(err, io.EOF) {
			detail = "The request body is empty; send a JSON object with the documented fields."
		}
		s.writeProblem(w, r, http.StatusBadRequest, "invalid_json", detail, nil)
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
	id, ok := s.pathID(w, r)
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
	id, ok := s.pathID(w, r)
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
	res, err := s.svc.Availability(r.Context(), q.DealershipID, q.ServiceTypeID, q.Date)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, newAvailabilityResponse(q, res))
}

func (s *Server) dealerships(w http.ResponseWriter, r *http.Request) {
	ds, err := s.svc.Dealerships(r.Context())
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, newDealershipsResponse(ds))
}

func (s *Server) serviceTypes(w http.ResponseWriter, r *http.Request) {
	sts, err := s.svc.ServiceTypes(r.Context())
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, newServiceTypesResponse(sts))
}

func (s *Server) customerVehicles(w http.ResponseWriter, r *http.Request) {
	id, ok := s.pathID(w, r)
	if !ok {
		return
	}
	vs, err := s.svc.CustomerVehicles(r.Context(), id)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, newVehiclesResponse(id, vs))
}

func (s *Server) customerAppointments(w http.ResponseWriter, r *http.Request) {
	id, ok := s.pathID(w, r)
	if !ok {
		return
	}
	as, err := s.svc.CustomerAppointments(r.Context(), id)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, customerAppointmentsResponse{CustomerID: id, Appointments: newAppointmentList(as)})
}

func (s *Server) daySchedule(w http.ResponseWriter, r *http.Request) {
	q, errs := parseDayScheduleQuery(r.PathValue("id"), r.URL.Query())
	if len(errs) > 0 {
		s.writeValidation(w, r, errs)
		return
	}
	day, err := s.svc.DaySchedule(r.Context(), q.DealershipID, q.Date, q.Status)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, dayScheduleResponse{
		DealershipID: q.DealershipID, TimeZone: day.TimeZone, Date: q.DateText, Appointments: newAppointmentList(day.Appointments),
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, r, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		s.writeProblem(w, r, http.StatusServiceUnavailable, "not_ready", "The database is unreachable.", nil)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{"status": "ready"})
}

// pathID parses the {id} path value, writing a 400 if it is not a UUID.
func (s *Server) pathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		s.writeValidation(w, r, fieldErrors{{Parameter: "id", Detail: "must be a UUID"}})
		return uuid.Nil, false
	}
	return id, true
}
