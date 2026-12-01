// Package httpapi exposes the booking use cases as a JSON REST API.
//
// Files: server.go (wiring and routes), dto.go (wire types and request
// validation), handlers.go (one function per endpoint), errors.go (error
// envelope and status mapping), middleware.go (request ID, deadline, access
// log, metrics, panic recovery), metrics.go and logging.go.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
)

// BookingService is what the handlers need from the booking use cases.
// Defined here, by its consumer, so handlers can be tested with any
// implementation; *booking.Service satisfies it.
type BookingService interface {
	Book(ctx context.Context, cmd booking.BookCommand) (appt domain.Appointment, replayed bool, err error)
	Get(ctx context.Context, id uuid.UUID) (domain.Appointment, error)
	Cancel(ctx context.Context, id uuid.UUID) (domain.Appointment, error)
	Availability(ctx context.Context, dealershipID, serviceTypeID uuid.UUID, date time.Time) (booking.AvailabilityResult, error)
	Dealerships(ctx context.Context) ([]domain.Dealership, error)
	ServiceTypes(ctx context.Context) ([]domain.ServiceType, error)
	CustomerVehicles(ctx context.Context, customerID uuid.UUID) ([]domain.Vehicle, error)
	CustomerAppointments(ctx context.Context, customerID uuid.UUID, after *booking.AppointmentCursor, limit int) ([]domain.Appointment, *booking.AppointmentCursor, error)
	DaySchedule(ctx context.Context, dealershipID uuid.UUID, date time.Time, status string) (booking.DaySchedule, error)
}

// Pinger reports database readiness.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Server holds the handler dependencies.
type Server struct {
	svc            BookingService
	db             Pinger
	log            *slog.Logger
	metrics        *Metrics
	allowedOrigins []string // CORS; empty means off
}

// New builds the HTTP handler with routes and middleware.
func New(svc BookingService, db Pinger, log *slog.Logger, metrics *Metrics, opts ...Option) http.Handler {
	s := &Server{svc: svc, db: db, log: log, metrics: metrics}
	for _, o := range opts {
		o(s)
	}
	mux := http.NewServeMux()
	for _, rt := range s.routes() {
		mux.Handle(rt.pattern, rt.handler)
	}
	return s.middleware(s.cors(s.jsonFallback(mux)))
}

type route struct {
	pattern string
	handler http.Handler
}

// routes lists every endpoint. A test checks each one is in api/openapi.yaml.
func (s *Server) routes() []route {
	f := func(pattern string, h http.HandlerFunc) route { return route{pattern, h} }
	return []route{
		// Reference data: what a client needs before it can book.
		f("GET /v1/dealerships", s.dealerships),
		f("GET /v1/service-types", s.serviceTypes),
		f("GET /v1/customers/{id}/vehicles", s.customerVehicles),
		// Booking.
		f("GET /v1/dealerships/{id}/availability", s.availability),
		f("POST /v1/appointments", s.book),
		f("GET /v1/appointments/{id}", s.get),
		f("POST /v1/appointments/{id}/cancel", s.cancel),
		// Lists: the service desk's day and the customer's bookings.
		f("GET /v1/dealerships/{id}/appointments", s.daySchedule),
		f("GET /v1/customers/{id}/appointments", s.customerAppointments),
		// Operations.
		f("GET /healthz", s.health),
		f("GET /readyz", s.ready),
		{"GET /metrics", s.metrics.Handler()},
		// Interactive documentation and the contract it reads.
		f("GET /docs", s.docs),
		f("GET /docs/init.js", s.docsInit),
		f("GET /openapi.yaml", s.openAPI),
	}
}

// jsonFallback answers unknown routes (404) and wrong methods (405) with the
// same JSON error envelope as every other error, instead of ServeMux's plain
// text. Matched routes go straight to the mux.
func (s *Server) jsonFallback(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		// Let the mux decide 404 versus 405 (it also sets the Allow header),
		// but discard its plain-text body.
		probe := &statusProbe{header: w.Header()}
		h.ServeHTTP(probe, r)
		if probe.status == http.StatusMethodNotAllowed {
			s.writeProblem(w, r, http.StatusMethodNotAllowed, "method_not_allowed",
				"Method "+r.Method+" is not allowed on this path; the Allow header lists the methods that are.", nil)
			return
		}
		s.writeProblem(w, r, http.StatusNotFound, "not_found", "No such route: "+r.Method+" "+r.URL.Path+".", nil)
	})
}

// statusProbe records the status a handler chose and drops its body.
type statusProbe struct {
	header http.Header
	status int
}

func (p *statusProbe) Header() http.Header { return p.header }
func (p *statusProbe) WriteHeader(code int) {
	if p.status == 0 {
		p.status = code
	}
}

func (p *statusProbe) Write(b []byte) (int, error) {
	p.WriteHeader(http.StatusOK)
	return len(b), nil
}
