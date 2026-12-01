package httpapi

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func validBookRequest() bookRequest {
	return bookRequest{
		DealershipID:  "d1000000-0000-0000-0000-000000000001",
		CustomerID:    "c1000000-0000-0000-0000-000000000001",
		VehicleID:     "f1000000-0000-0000-0000-000000000001",
		ServiceTypeID: "a1000000-0000-0000-0000-000000000001",
		StartTime:     "2026-12-07T10:00:00Z",
	}
}

func TestBookRequestToCommand(t *testing.T) {
	tests := []struct {
		name      string
		mod       func(*bookRequest)
		key       string
		badFields []string
	}{
		{name: "valid", mod: func(*bookRequest) {}},
		{name: "offset time is accepted", mod: func(r *bookRequest) { r.StartTime = "2026-12-07T17:00:00+07:00" }},
		{name: "every bad field is reported at once", mod: func(r *bookRequest) {
			*r = bookRequest{DealershipID: "x", CustomerID: "", VehicleID: "1", ServiceTypeID: "nope", StartTime: "tomorrow"}
		}, badFields: []string{"dealership_id", "customer_id", "vehicle_id", "service_type_id", "start_time"}},
		{name: "seconds are rejected", mod: func(r *bookRequest) { r.StartTime = "2026-12-07T10:00:30Z" }, badFields: []string{"start_time"}},
		{name: "sub-second precision is rejected", mod: func(r *bookRequest) { r.StartTime = "2026-12-07T10:00:00.5Z" }, badFields: []string{"start_time"}},
		{name: "idempotency key too long", mod: func(*bookRequest) {}, key: strings.Repeat("k", 129), badFields: []string{"Idempotency-Key"}},
		{name: "idempotency key at the limit", mod: func(*bookRequest) {}, key: strings.Repeat("k", 128)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validBookRequest()
			tt.mod(&req)
			cmd, errs := req.toCommand(tt.key)
			if len(errs) != len(tt.badFields) {
				t.Fatalf("errors = %v, want fields %v", errs, tt.badFields)
			}
			for _, f := range tt.badFields {
				if errs[f] == "" {
					t.Errorf("missing error for %s in %v", f, errs)
				}
			}
			if len(errs) == 0 && cmd.IdempotencyKey != tt.key {
				t.Errorf("idempotency key = %q, want %q", cmd.IdempotencyKey, tt.key)
			}
		})
	}
}

func TestBookRequestToCommandKeepsTheInstant(t *testing.T) {
	req := validBookRequest()
	req.StartTime = "2026-12-07T17:00:00+07:00"
	cmd, _ := req.toCommand("")
	if want := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC); !cmd.Start.Equal(want) {
		t.Errorf("start = %v, want %v", cmd.Start, want)
	}
}

func TestParseAvailabilityQuery(t *testing.T) {
	q, errs := parseAvailabilityQuery("d1000000-0000-0000-0000-000000000001",
		url.Values{"service_type_id": {"a1000000-0000-0000-0000-000000000001"}, "date": {"2026-12-07"}})
	if len(errs) != 0 || q.DateText != "2026-12-07" || q.Date.Day() != 7 {
		t.Fatalf("got %+v, %v", q, errs)
	}
	_, errs = parseAvailabilityQuery("x", url.Values{"date": {"07/12/2026"}})
	for _, f := range []string{"id", "service_type_id", "date"} {
		if errs[f] == "" {
			t.Errorf("missing error for %s in %v", f, errs)
		}
	}
}

func TestAvailabilityResponseIsNeverNullAndAlwaysUTC(t *testing.T) {
	if got := newAvailabilityResponse(availabilityQuery{}, nil).Slots; got == nil || len(got) != 0 {
		t.Errorf("slots = %#v, want empty non-nil slice", got)
	}
	la, _ := time.LoadLocation("America/Los_Angeles")
	got := newAvailabilityResponse(availabilityQuery{}, []time.Time{time.Date(2026, 12, 7, 9, 0, 0, 0, la)}).Slots[0]
	if got.Location() != time.UTC || got.Hour() != 17 {
		t.Errorf("slot = %v, want 17:00 UTC", got)
	}
}
