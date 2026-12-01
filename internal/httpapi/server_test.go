package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hlaing-dev/keyloop-challenge/internal/booking"
	"github.com/hlaing-dev/keyloop-challenge/internal/domain"
	"github.com/hlaing-dev/keyloop-challenge/internal/httpapi"
	seed "github.com/hlaing-dev/keyloop-challenge/internal/testfixture"
)

type okPinger struct{}

func (okPinger) Ping(context.Context) error { return nil }

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newServerWith(t, seed.Memory())
}

func newServerWith(t *testing.T, store booking.Store) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := httpapi.NewMetrics()
	svc := booking.New(store,
		booking.WithClock(func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }),
		booking.WithMetrics(m), booking.WithLogger(log))
	ts := httptest.NewServer(httpapi.New(svc, okPinger{}, log, m))
	t.Cleanup(ts.Close)
	return ts
}

func bookBody(start string) string {
	return bookBodyFor(seed.CustomerJane, seed.VehicleJane, start)
}

func bookBodyFor(customer, vehicle uuid.UUID, start string) string {
	return `{"dealership_id":"` + seed.Dealership.String() +
		`","customer_id":"` + customer.String() +
		`","vehicle_id":"` + vehicle.String() +
		`","service_type_id":"` + seed.OilChange.String() +
		`","start_time":"` + start + `"}`
}

func do(t *testing.T, method, url, body string, hdr map[string]string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func errCode(body map[string]any) string {
	c, _ := body["code"].(string)
	return c
}

// problemFields returns the "where" of each entry in an RFC 9457 errors list:
// "#/name" for the body, "param:name" or "header:name".
func problemFields(body map[string]any) []string {
	var out []string
	list, _ := body["errors"].([]any)
	for _, e := range list {
		m, _ := e.(map[string]any)
		switch {
		case m["pointer"] != nil:
			out = append(out, m["pointer"].(string))
		case m["parameter"] != nil:
			out = append(out, "param:"+m["parameter"].(string))
		case m["header"] != nil:
			out = append(out, "header:"+m["header"].(string))
		}
	}
	return out
}

func TestBookGetCancelFlow(t *testing.T) {
	ts := newServer(t)

	resp, body := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("book status = %d, body %v", resp.StatusCode, body)
	}
	id := body["id"].(string)
	if loc := resp.Header.Get("Location"); loc != "/v1/appointments/"+id {
		t.Errorf("Location = %q", loc)
	}
	if body["end_time"] != "2026-12-07T11:00:00Z" {
		t.Errorf("end_time = %v", body["end_time"])
	}
	if tech := body["technician"].(map[string]any); tech["name"] != "Alice" {
		t.Errorf("technician = %v", tech)
	}

	resp, body = do(t, "GET", ts.URL+"/v1/appointments/"+id, "", nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "confirmed" {
		t.Errorf("get: %d %v", resp.StatusCode, body)
	}

	resp, body = do(t, "POST", ts.URL+"/v1/appointments/"+id+"/cancel", "", nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "cancelled" {
		t.Errorf("cancel: %d %v", resp.StatusCode, body)
	}
	resp, body = do(t, "POST", ts.URL+"/v1/appointments/"+id+"/cancel", "", nil)
	if resp.StatusCode != http.StatusConflict || errCode(body) != "already_cancelled" {
		t.Errorf("second cancel: %d %v", resp.StatusCode, body)
	}
}

func TestBookErrorMapping(t *testing.T) {
	ts := newServer(t)
	// Fill both bays at 10:00, one with Jane's car and one with Tom's.
	for _, body := range []string{
		bookBody("2026-12-07T10:00:00Z"),
		bookBodyFor(seed.CustomerTom, seed.VehicleTom, "2026-12-07T10:00:00Z"),
	} {
		if resp, out := do(t, "POST", ts.URL+"/v1/appointments", body, nil); resp.StatusCode != 201 {
			t.Fatalf("setup: %d %v", resp.StatusCode, out)
		}
	}

	tests := []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"no capacity", bookBody("2026-12-07T10:30:00Z"), 409, "no_capacity"},
		{"outside opening hours", bookBody("2026-12-07T17:30:00Z"), 422, "outside_opening_hours"},
		{"in the past", bookBody("2026-11-01T10:00:00Z"), 422, "start_in_past"},
		{"bad time format", bookBody("7 Dec 10am"), 400, "validation_failed"},
		{"malformed JSON", `{"dealership_id":`, 400, "invalid_json"},
		{"unknown field", `{"foo":"bar"}`, 400, "invalid_json"},
		{"bad uuid", strings.Replace(bookBody("2026-12-07T12:00:00Z"), seed.VehicleJane.String(), "nope", 1), 400, "validation_failed"},
		{"vehicle not owned", strings.Replace(bookBody("2026-12-07T12:00:00Z"), seed.VehicleJane.String(), seed.VehicleTom.String(), 1), 422, "vehicle_not_owned_by_customer"},
		{"unknown dealership", strings.Replace(bookBody("2026-12-07T12:00:00Z"), seed.Dealership.String(), "00000000-0000-0000-0000-000000000000", 1), 404, "not_found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := do(t, "POST", ts.URL+"/v1/appointments", tt.body, nil)
			if resp.StatusCode != tt.status || errCode(body) != tt.code {
				t.Errorf("got %d %q, want %d %q (body %v)", resp.StatusCode, errCode(body), tt.status, tt.code, body)
			}
		})
	}
}

func TestBookSameVehicleOverlapping(t *testing.T) {
	ts := newServer(t)
	if resp, body := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), nil); resp.StatusCode != 201 {
		t.Fatalf("setup: %d %v", resp.StatusCode, body)
	}

	resp, body := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:30:00Z"), nil)
	if resp.StatusCode != http.StatusConflict || errCode(body) != "vehicle_already_booked" {
		t.Errorf("got %d %q, want 409 vehicle_already_booked (body %v)", resp.StatusCode, errCode(body), body)
	}
}

func TestIdempotencyKeyHeader(t *testing.T) {
	ts := newServer(t)
	h := map[string]string{"Idempotency-Key": "abc-1"}

	r1, b1 := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), h)
	r2, b2 := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), h)
	if r1.StatusCode != 201 || r2.StatusCode != 201 || b1["id"] != b2["id"] {
		t.Fatalf("replay: %d %v / %d %v", r1.StatusCode, b1["id"], r2.StatusCode, b2["id"])
	}
	if r2.Header.Get("Idempotent-Replayed") != "true" || r1.Header.Get("Idempotent-Replayed") != "" {
		t.Errorf("Idempotent-Replayed header wrong")
	}
	r3, b3 := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T13:00:00Z"), h)
	if r3.StatusCode != 422 || errCode(b3) != "idempotency_key_reused" {
		t.Errorf("reuse with different body: %d %v", r3.StatusCode, b3)
	}
}

func TestAvailabilityEndpoint(t *testing.T) {
	ts := newServer(t)
	url := ts.URL + "/v1/dealerships/" + seed.Dealership.String() + "/availability?service_type_id=" + seed.OilChange.String() + "&date=2026-12-07"

	resp, body := do(t, "GET", url, "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d %v", resp.StatusCode, body)
	}
	slots := body["available_start_times"].([]any)
	// 60-min job, 08:00 to 17:00 on a 30-min grid = 19 starts.
	if len(slots) != 19 || slots[0] != "2026-12-07T08:00:00Z" {
		t.Errorf("slots = %v", slots)
	}

	resp, body = do(t, "GET", ts.URL+"/v1/dealerships/"+seed.Dealership.String()+"/availability?date=bad", "", nil)
	if resp.StatusCode != 400 {
		t.Errorf("bad query: %d %v", resp.StatusCode, body)
	}
	if f := problemFields(body); !slices.Contains(f, "param:service_type_id") || !slices.Contains(f, "param:date") {
		t.Errorf("expected service_type_id and date parameter errors, got %v", f)
	}
}

func TestRequestIDAndOps(t *testing.T) {
	ts := newServer(t)

	resp, _ := do(t, "GET", ts.URL+"/healthz", "", map[string]string{"X-Request-ID": "trace-42"})
	if resp.Header.Get("X-Request-ID") != "trace-42" {
		t.Errorf("request id not echoed: %q", resp.Header.Get("X-Request-ID"))
	}
	resp, _ = do(t, "GET", ts.URL+"/healthz", "", map[string]string{"X-Request-ID": "bad id <script>"})
	if got := resp.Header.Get("X-Request-ID"); got == "" || strings.Contains(got, " ") {
		t.Errorf("unsafe request id should be replaced, got %q", got)
	}
	if resp, _ := do(t, "GET", ts.URL+"/readyz", "", nil); resp.StatusCode != 200 {
		t.Errorf("readyz = %d", resp.StatusCode)
	}

	do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), nil)
	r, err := http.Get(ts.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	for _, want := range []string{
		`bookings_total{outcome="confirmed"} 1`,
		`http_requests_total{method="POST",route="POST /v1/appointments",status="201"} 1`,
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}

// busyStore fails reservations as if the dealership lock timed out.
type busyStore struct{ booking.Store }

func (busyStore) Reserve(context.Context, booking.ReserveRequest) (domain.Appointment, error) {
	return domain.Appointment{}, domain.ErrUnavailable
}

func TestBusyDealershipReturns503WithRetryAfter(t *testing.T) {
	ts := newServerWith(t, busyStore{seed.Memory()})

	resp, body := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), nil)

	if resp.StatusCode != http.StatusServiceUnavailable || errCode(body) != "temporarily_unavailable" {
		t.Errorf("got %d %q, want 503 temporarily_unavailable", resp.StatusCode, errCode(body))
	}
	if resp.Header.Get("Retry-After") != "1" {
		t.Errorf("Retry-After = %q, want 1", resp.Header.Get("Retry-After"))
	}
}

// Unknown routes and wrong methods use the same JSON error envelope as every
// other error, and 405 keeps the Allow header.
func TestUnknownRouteAndWrongMethodAreJSON(t *testing.T) {
	ts := newServer(t)

	resp, body := do(t, "GET", ts.URL+"/v1/nope", "", nil)
	if resp.StatusCode != http.StatusNotFound || errCode(body) != "not_found" || resp.Header.Get("Content-Type") != "application/problem+json" {
		t.Errorf("unknown route: %d %v %q", resp.StatusCode, body, resp.Header.Get("Content-Type"))
	}

	resp, body = do(t, "DELETE", ts.URL+"/v1/appointments/"+uuid.NewString(), "", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed || errCode(body) != "method_not_allowed" {
		t.Errorf("wrong method: %d %v", resp.StatusCode, body)
	}
	if allow := resp.Header.Get("Allow"); !strings.Contains(allow, "GET") {
		t.Errorf("Allow = %q, want it to list GET", allow)
	}
}

func TestStartTimeMustBeAWholeMinute(t *testing.T) {
	ts := newServer(t)
	resp, body := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:30Z"), nil)
	if resp.StatusCode != http.StatusBadRequest || !slices.Equal(problemFields(body), []string{"#/start_time"}) {
		t.Errorf("got %d %v, want 400 with a #/start_time error", resp.StatusCode, body)
	}
}

// panicService proves the handlers depend on the BookingService interface,
// not on the concrete service, and that a panic becomes a clean JSON 500.
type panicService struct{ httpapi.BookingService }

func (panicService) Get(context.Context, uuid.UUID) (domain.Appointment, error) { panic("boom") }

func TestPanicInServiceReturnsJSON500(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(httpapi.New(panicService{}, okPinger{}, log, httpapi.NewMetrics()))
	t.Cleanup(ts.Close)
	resp, body := do(t, "GET", ts.URL+"/v1/appointments/"+uuid.NewString(), "", nil)
	if resp.StatusCode != http.StatusInternalServerError || errCode(body) != "internal" {
		t.Errorf("got %d %v", resp.StatusCode, body)
	}
}

// Errors follow RFC 9457: problem+json, a documented type per code, a
// specific detail, and the request ID that matches the server log.
func TestErrorsAreProblemDetails(t *testing.T) {
	ts := newServer(t)
	missing := "00000000-0000-0000-0000-000000000000"
	resp, body := do(t, "GET", ts.URL+"/v1/appointments/"+missing, "", map[string]string{"X-Request-ID": "trace-42"})
	if resp.Header.Get("Content-Type") != "application/problem+json" {
		t.Errorf("Content-Type = %q", resp.Header.Get("Content-Type"))
	}
	want := map[string]any{
		"type":       "https://github.com/hlaing-dev/keyloop-challenge/blob/main/docs/errors.md#not_found",
		"title":      "Not found",
		"status":     float64(404),
		"detail":     "Appointment " + missing + " does not exist.",
		"code":       "not_found",
		"request_id": "trace-42",
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
}

func TestValidationErrorsPointAtEachInput(t *testing.T) {
	ts := newServer(t)
	resp, body := do(t, "POST", ts.URL+"/v1/appointments",
		`{"dealership_id":"x","customer_id":"`+seed.CustomerJane.String()+`","vehicle_id":"`+seed.VehicleJane.String()+
			`","service_type_id":"`+seed.OilChange.String()+`","start_time":"2026-12-07T10:00:30Z"}`,
		map[string]string{"Idempotency-Key": strings.Repeat("k", 129)})
	if resp.StatusCode != 400 || errCode(body) != "validation_failed" || body["detail"] != "3 inputs are invalid." {
		t.Fatalf("got %d %v", resp.StatusCode, body)
	}
	if got := problemFields(body); !slices.Equal(got, []string{"#/dealership_id", "#/start_time", "header:Idempotency-Key"}) {
		t.Errorf("errors point at %v", got)
	}
	resp, body = do(t, "GET", ts.URL+"/v1/appointments/not-a-uuid", "", nil)
	if resp.StatusCode != 400 || !slices.Equal(problemFields(body), []string{"param:id"}) {
		t.Errorf("bad path id: %d %v", resp.StatusCode, body)
	}
}

// A vehicle clash names the appointment that blocks it.
func TestVehicleClashNamesTheConflictingAppointment(t *testing.T) {
	ts := newServer(t)
	_, first := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), nil)
	resp, body := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:30:00Z"), nil)
	if resp.StatusCode != 409 || body["conflicting_appointment_id"] != first["id"] {
		t.Fatalf("got %d %v, want conflicting_appointment_id %v", resp.StatusCode, body, first["id"])
	}
	if d, _ := body["detail"].(string); !strings.Contains(d, "2026-12-07T10:00:00Z") || !strings.Contains(d, "2026-12-07T11:00:00Z") {
		t.Errorf("detail = %q, want the conflicting times", d)
	}
}

// One resource, one representation: the response to the booking, a later
// read and the list of fields are exactly the same.
func TestBookAndGetReturnTheSameRepresentation(t *testing.T) {
	ts := newServer(t)
	raw := func(method, url, body string) []byte {
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return b
	}
	created := raw("POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"))
	var a map[string]any
	if err := json.Unmarshal(created, &a); err != nil {
		t.Fatal(err)
	}
	read := raw("GET", ts.URL+"/v1/appointments/"+a["id"].(string), "")
	if !bytes.Equal(created, read) {
		t.Errorf("POST and GET differ:\n%s\n%s", created, read)
	}
	st := a["service_type"].(map[string]any)
	if a["dealership"].(map[string]any)["time_zone"] != "Europe/London" || st["name"] != "Oil change" || st["duration_minutes"] != float64(60) {
		t.Errorf("appointment = %v", a)
	}
	if c := a["created_at"].(string); strings.Contains(c, ".") {
		t.Errorf("created_at = %q, want whole seconds", c)
	}
}

// A client can discover everything it needs to book, then see the result on
// the dealership's day and in the customer's list.
func TestDiscoveryAndListEndpoints(t *testing.T) {
	ts := newServer(t)

	resp, body := do(t, "GET", ts.URL+"/v1/dealerships", "", nil)
	ds, _ := body["dealerships"].([]any)
	if resp.StatusCode != 200 || len(ds) != 1 {
		t.Fatalf("dealerships: %d %v", resp.StatusCode, body)
	}
	d := ds[0].(map[string]any)
	if d["id"] != seed.Dealership.String() || d["time_zone"] != "Europe/London" || d["opens_at"] != "08:00" || d["closes_at"] != "18:00" {
		t.Errorf("dealership = %v", d)
	}

	_, body = do(t, "GET", ts.URL+"/v1/service-types", "", nil)
	sts, _ := body["service_types"].([]any)
	if len(sts) != 4 || sts[0].(map[string]any)["name"] != "Annual service" || sts[0].(map[string]any)["required_skill"] != "general" {
		t.Errorf("service types = %v", body)
	}

	_, body = do(t, "GET", ts.URL+"/v1/customers/"+seed.CustomerJane.String()+"/vehicles", "", nil)
	vs, _ := body["vehicles"].([]any)
	if len(vs) != 1 || vs[0].(map[string]any)["id"] != seed.VehicleJane.String() || vs[0].(map[string]any)["make"] != "Volkswagen" {
		t.Errorf("vehicles = %v", body)
	}

	_, booked := do(t, "POST", ts.URL+"/v1/appointments", bookBody("2026-12-07T10:00:00Z"), nil)
	resp, body = do(t, "GET", ts.URL+"/v1/dealerships/"+seed.Dealership.String()+"/appointments?date=2026-12-07", "", nil)
	list, _ := body["appointments"].([]any)
	if resp.StatusCode != 200 || body["time_zone"] != "Europe/London" || len(list) != 1 || list[0].(map[string]any)["id"] != booked["id"] {
		t.Errorf("day schedule: %d %v", resp.StatusCode, body)
	}
	_, body = do(t, "GET", ts.URL+"/v1/dealerships/"+seed.Dealership.String()+"/appointments?date=2026-12-08", "", nil)
	if list, _ := body["appointments"].([]any); list == nil || len(list) != 0 {
		t.Errorf("empty day must be [], got %v", body["appointments"])
	}
	_, body = do(t, "GET", ts.URL+"/v1/customers/"+seed.CustomerJane.String()+"/appointments", "", nil)
	if list, _ := body["appointments"].([]any); len(list) != 1 {
		t.Errorf("customer appointments = %v", body)
	}
}

func TestListEndpointErrors(t *testing.T) {
	ts := newServer(t)
	resp, body := do(t, "GET", ts.URL+"/v1/customers/"+uuid.NewString()+"/vehicles", "", nil)
	if resp.StatusCode != 404 || !strings.HasPrefix(body["detail"].(string), "Customer ") {
		t.Errorf("unknown customer: %d %v", resp.StatusCode, body)
	}
	resp, body = do(t, "GET", ts.URL+"/v1/dealerships/"+seed.Dealership.String()+"/appointments?date=7-12-2026&status=pending", "", nil)
	if resp.StatusCode != 400 || !slices.Equal(problemFields(body), []string{"param:date", "param:status"}) {
		t.Errorf("bad query: %d %v", resp.StatusCode, body)
	}
	resp, _ = do(t, "GET", ts.URL+"/v1/dealerships/"+uuid.NewString()+"/appointments?date=2026-12-07", "", nil)
	if resp.StatusCode != 404 {
		t.Errorf("unknown dealership: %d", resp.StatusCode)
	}
}

func TestBodyAndHeaderRules(t *testing.T) {
	ts := newServer(t)
	post := func(contentType, body string, hdr map[string]string) (*http.Response, map[string]any) {
		req, _ := http.NewRequest("POST", ts.URL+"/v1/appointments", strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}
	valid := bookBody("2026-12-07T10:00:00Z")
	cases := []struct {
		name, contentType, body string
		hdr                     map[string]string
		status                  int
		code                    string
	}{
		{"text/plain is refused (no CORS-free simple request)", "text/plain", valid, nil, 415, "unsupported_media_type"},
		{"missing content type", "", valid, nil, 415, "unsupported_media_type"},
		{"charset parameter is fine", "application/json; charset=utf-8", valid, nil, 201, ""},
		{"body over 16 KB", "application/json", `{"dealership_id":"` + strings.Repeat("x", 17<<10) + `"}`, nil, 413, "payload_too_large"},
		{"data after the object", "application/json", valid + `{}`, nil, 400, "invalid_json"},
		{"non-ASCII idempotency key", "application/json", bookBodyFor(seed.CustomerTom, seed.VehicleTom, "2026-12-07T12:00:00Z"), map[string]string{"Idempotency-Key": "clé-1"}, 400, "validation_failed"},
	}
	for _, c := range cases {
		resp, body := post(c.contentType, c.body, c.hdr)
		if resp.StatusCode != c.status || (c.code != "" && errCode(body) != c.code) {
			t.Errorf("%s: got %d %v, want %d %s", c.name, resp.StatusCode, body, c.status, c.code)
		}
	}
}

func TestCustomerAppointmentsPagingOverHTTP(t *testing.T) {
	ts := newServer(t)
	for _, start := range []string{"2026-12-07T09:00:00Z", "2026-12-07T11:00:00Z", "2026-12-07T13:00:00Z"} {
		if resp, body := do(t, "POST", ts.URL+"/v1/appointments", bookBody(start), nil); resp.StatusCode != 201 {
			t.Fatalf("book %s: %d %v", start, resp.StatusCode, body)
		}
	}
	base := ts.URL + "/v1/customers/" + seed.CustomerJane.String() + "/appointments"
	_, body := do(t, "GET", base+"?limit=2", "", nil)
	cursor, _ := body["next_cursor"].(string)
	if list, _ := body["appointments"].([]any); len(list) != 2 || cursor == "" {
		t.Fatalf("first page = %v", body)
	}
	_, body = do(t, "GET", base+"?limit=2&cursor="+cursor, "", nil)
	if list, _ := body["appointments"].([]any); len(list) != 1 || body["next_cursor"] != nil {
		t.Errorf("second page = %v", body)
	}
	resp, body := do(t, "GET", base+"?limit=0&cursor=not-a-cursor", "", nil)
	if resp.StatusCode != 400 || !slices.Equal(problemFields(body), []string{"param:limit", "param:cursor"}) {
		t.Errorf("bad paging input: %d %v", resp.StatusCode, body)
	}
}
