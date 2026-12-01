#!/usr/bin/env bash
# End-to-end walkthrough against a running API (make run): every booking rule,
# step by step. Uses a far-future date so it never hits "start_in_past". The
# data is fixed, so reset it first (docker compose down -v) to rerun it.
# Requires: curl, jq.
set -euo pipefail

API=${API:-http://localhost:8080}
DATE=2030-01-07 # a Monday; London is on GMT in January, so local time == UTC
DEALER=d1000000-0000-0000-0000-000000000001
JANE=c1000000-0000-0000-0000-000000000001
JANE_CAR=f1000000-0000-0000-0000-000000000001
TOM=c1000000-0000-0000-0000-000000000002
TOM_CAR=f1000000-0000-0000-0000-000000000002
OIL=a1000000-0000-0000-0000-000000000001 # 60 min, general
TYRES=a1000000-0000-0000-0000-000000000004 # 45 min, tyres (only Alice)

step() { printf '\n\033[1m== %s\033[0m\n' "$*"; }

book() { # customer vehicle service start [idempotency-key]
  local hdr=()
  [[ -n "${5:-}" ]] && hdr=(-H "Idempotency-Key: $5")
  curl -s -w '\nHTTP %{http_code}\n' -X POST "$API/v1/appointments" \
    -H 'Content-Type: application/json' "${hdr[@]+"${hdr[@]}"}" \
    -d "{\"dealership_id\":\"$DEALER\",\"customer_id\":\"$1\",\"vehicle_id\":\"$2\",\"service_type_id\":\"$3\",\"start_time\":\"$4\"}"
}

step "Health"
# The container is up before migrations finish, so wait (up to 30 s) for readiness.
for _ in $(seq 30); do curl -sf "$API/readyz" >/dev/null && break; sleep 1; done
curl -sf "$API/readyz" || { echo "API not reachable at $API (start it with: make run)"; exit 1; }; echo

step "Availability for an oil change on $DATE (first 5 slots)"
curl -s "$API/v1/dealerships/$DEALER/availability?service_type_id=$OIL&date=$DATE" | jq '.available_start_times[:5]'

step "Book oil change 10:00 for Jane -> Alice, Bay 1"
OUT=$(book $JANE $JANE_CAR $OIL "${DATE}T10:00:00Z" "demo-key-1")
echo "$OUT" | head -1 | jq '{id, status, technician: .technician.name, bay: .service_bay.name, start_time, end_time}'
echo "$OUT" | tail -1
ID=$(echo "$OUT" | head -1 | jq -r .id)

step "Same request again with the same Idempotency-Key -> same appointment, no double booking"
book $JANE $JANE_CAR $OIL "${DATE}T10:00:00Z" "demo-key-1" | head -1 | jq '{id, technician: .technician.name}'

step "Book oil change 10:30 for Tom -> Alice is busy, so Ben, Bay 2"
OUT2=$(book $TOM $TOM_CAR $OIL "${DATE}T10:30:00Z")
echo "$OUT2" | head -1 | jq '{technician: .technician.name, bay: .service_bay.name}'
ID2=$(echo "$OUT2" | head -1 | jq -r .id)

step "Tom's car again at 11:00 -> Alice and Bay 1 are free, but his car is in Bay 2 until 11:30 -> 409 vehicle_already_booked"
book $TOM $TOM_CAR $OIL "${DATE}T11:00:00Z"

step "Back-to-back: Jane's oil change 11:00 -> Alice and Bay 1 again (half-open intervals)"
book $JANE $JANE_CAR $OIL "${DATE}T11:00:00Z" | head -1 | jq '{technician: .technician.name, bay: .service_bay.name}'

step "Tyres for Tom 11:30 -> Bay 2 is free, but only Alice does tyres and she is busy until 12:00 -> 409 no_capacity"
book $TOM $TOM_CAR $TYRES "${DATE}T11:30:00Z"

step "Outside opening hours (17:30 + 60 min > 18:00) -> 422"
book $JANE $JANE_CAR $OIL "${DATE}T17:30:00Z"

step "Vehicle does not belong to customer -> 422"
book $JANE $TOM_CAR $OIL "${DATE}T14:00:00Z"

step "Cancel Tom's 10:30 booking -> Ben, Bay 2 and Tom's car are released"
curl -s -X POST "$API/v1/appointments/$ID2/cancel" | jq '{id, status}'

step "Tom's car at 11:00 again -> now succeeds (Ben, Bay 2)"
book $TOM $TOM_CAR $OIL "${DATE}T11:00:00Z" | head -1 | jq '{technician: .technician.name, bay: .service_bay.name}'

step "Metrics (booking outcomes)"
curl -s "$API/metrics" | grep '^bookings_total'
