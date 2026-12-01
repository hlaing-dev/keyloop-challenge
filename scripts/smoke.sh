#!/usr/bin/env bash
# End-to-end walkthrough against a running API (make run): every booking rule,
# step by step. Uses a far-future date so it never hits "start_in_past". The
# data is fixed, so reset it first (docker compose down -v) to rerun it.
# Requires: curl, jq.
set -euo pipefail

API=${API:-http://localhost:8080}
DATE=2030-01-07 # a Monday; London is on GMT in January, so local time == UTC
# The customers are the seeded demo customers. In production their IDs come
# from authentication; everything else below is discovered through the API.
JANE=c1000000-0000-0000-0000-000000000001
TOM=c1000000-0000-0000-0000-000000000002

step() { printf '\n\033[1m== %s\033[0m\n' "$*"; }

N=0
# request METHOD PATH [JSON_BODY] [IDEMPOTENCY_KEY] [JQ_FILTER]
# Prints what was sent, the response status line, the headers that matter and
# the response body, pretty-printed. The raw body is kept in $BODY.
request() {
  local method=$1 path=$2 data=${3:-} key=${4:-} filter=${5:-.}
  local args=(-s -i -X "$method" "$API$path" -H "X-Request-ID: demo-$((++N))")
  [[ -n $data ]] && args+=(-H 'Content-Type: application/json' -d "$data")
  [[ -n $key ]] && args+=(-H "Idempotency-Key: $key")
  printf '\033[2m> %s %s%s\033[0m\n' "$method" "$path" "${key:+   (Idempotency-Key: $key)}"
  local resp
  resp=$(curl "${args[@]}" | tr -d '\r')
  BODY=${resp#*$'\n\n'}
  printf '%s\n' "${resp%%$'\n\n'*}" | grep -E '^HTTP/|^(Content-Type|Location|Idempotent-Replayed|Retry-After|Allow):' | sed 's/^/< /'
  if [[ -n $BODY ]]; then printf '%s\n' "$BODY" | jq "$filter"; fi
}

book() { # customer vehicle service start [idempotency-key]
  request POST /v1/appointments \
    "{\"dealership_id\":\"$DEALER\",\"customer_id\":\"$1\",\"vehicle_id\":\"$2\",\"service_type_id\":\"$3\",\"start_time\":\"$4\"}" "${5:-}"
}

step "Health"
# The container is up before migrations finish, so wait (up to 30 s) for readiness.
for _ in $(seq 30); do curl -sf "$API/readyz" >/dev/null && break; sleep 1; done
curl -sf "$API/readyz" || { echo "API not reachable at $API (start it with: make run)"; exit 1; }; echo

step "Which dealerships can I book at?"
request GET /v1/dealerships
DEALER=$(jq -r '.dealerships[0].id' <<<"$BODY")

step "Which services do they offer?"
request GET /v1/service-types
OIL=$(jq -r '.service_types[] | select(.name == "Oil change") | .id' <<<"$BODY")
TYRES=$(jq -r '.service_types[] | select(.name == "Tyre replacement") | .id' <<<"$BODY")

step "Jane's cars"
request GET "/v1/customers/$JANE/vehicles"
JANE_CAR=$(jq -r '.vehicles[0].id' <<<"$BODY")
TOM_CAR=$(curl -s "$API/v1/customers/$TOM/vehicles" | jq -r '.vehicles[0].id') # Tom's car, fetched quietly

step "Availability for an oil change on $DATE (first 5 of the free start times shown)"
request GET "/v1/dealerships/$DEALER/availability?service_type_id=$OIL&date=$DATE" "" "" '.available_start_times |= .[:5]'

step "Book oil change 10:00 for Jane -> 201, Alice and Bay 1"
book $JANE $JANE_CAR $OIL "${DATE}T10:00:00Z" "demo-key-1"
ID=$(jq -r .id <<<"$BODY")

step "Read it back -> 200, exactly the same representation"
request GET "/v1/appointments/$ID"

step "Same request again with the same Idempotency-Key -> the same appointment, no second booking"
book $JANE $JANE_CAR $OIL "${DATE}T10:00:00Z" "demo-key-1"

step "Book oil change 10:30 for Tom -> Alice is busy, so Ben and Bay 2"
book $TOM $TOM_CAR $OIL "${DATE}T10:30:00Z"
ID2=$(jq -r .id <<<"$BODY")

step "Tom's car again at 11:00 -> Alice and Bay 1 are free, but his car is in Bay 2 until 11:30 -> 409"
book $TOM $TOM_CAR $OIL "${DATE}T11:00:00Z"

step "Back-to-back: Jane's oil change 11:00 -> Alice and Bay 1 again (half-open intervals)"
book $JANE $JANE_CAR $OIL "${DATE}T11:00:00Z"

step "Tyres for Tom 11:30 -> Bay 2 is free, but only Alice does tyres and she is busy until 12:00 -> 409"
book $TOM $TOM_CAR $TYRES "${DATE}T11:30:00Z"

step "Invalid request: a dealership ID that is not a UUID and a start time with seconds -> 400, every input listed"
request POST /v1/appointments "{\"dealership_id\":\"bristol\",\"customer_id\":\"$JANE\",\"vehicle_id\":\"$JANE_CAR\",\"service_type_id\":\"$OIL\",\"start_time\":\"${DATE}T14:00:30Z\"}"

step "Outside opening hours (17:30 + 60 min > 18:00) -> 422"
book $JANE $JANE_CAR $OIL "${DATE}T17:30:00Z"

step "Vehicle does not belong to the customer -> 422"
book $JANE $TOM_CAR $OIL "${DATE}T14:00:00Z"

step "Cancel Tom's 10:30 booking -> 200, status cancelled; Ben, Bay 2 and Tom's car are free again"
request POST "/v1/appointments/$ID2/cancel"

step "Tom's car at 11:00 again -> now 201 (Ben, Bay 2)"
book $TOM $TOM_CAR $OIL "${DATE}T11:00:00Z"

step "The service desk's day: every appointment at the dealership on $DATE (each shown as time, service, technician, bay, status)"
request GET "/v1/dealerships/$DEALER/appointments?date=$DATE" "" "" \
  '.appointments |= map({start_time, service: .service_type.name, technician: .technician.name, bay: .service_bay.name, status})'

step "Metrics (booking outcomes)"
curl -s "$API/metrics" | grep '^bookings_total'
