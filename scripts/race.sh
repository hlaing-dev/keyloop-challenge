#!/usr/bin/env bash
# Race demo against a running API (make run). Two scenarios, each sending all
# its booking requests at the same moment, without an Idempotency-Key:
#
#   1. The same car, 20 times (Bristol). Exactly one may be booked.
#   2. Ten different cars of a fleet customer, at a dealership with only three
#      technicians and three bays (Manchester). Exactly three may be booked,
#      each with a different technician and a different bay.
#
# Every request is listed with its answer. Then the script asks the API what
# was actually stored, and exits non-zero unless it is exactly right, so CI
# can run it too. SCENARIO=1 or SCENARIO=2 runs only one.
# Works once per clean start (docker compose down -v), or pass another day:
# DATE=2030-01-16 make race.
# Requires: curl, jq.
set -euo pipefail

source "$(dirname "$0")/api-url.sh"
DATE=${DATE:-2030-01-09}
START="${DATE}T10:00:00Z"
OIL=a1000000-0000-0000-0000-000000000001

if [ -t 1 ]; then G=$'\e[32m'; R=$'\e[31m'; B=$'\e[1m'; D=$'\e[2m'; X=$'\e[0m'; else G= R= B= D= X=; fi

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

dealer_name() { curl -s "$API/v1/dealerships" | jq -r --arg id "$1" '.dealerships[] | select(.id == $id) | .name'; }
car_name() { curl -s "$API/v1/customers/$1/vehicles" | jq -r --arg id "$2" '.vehicles[] | select(.id == $id) | .make + " " + .model'; }

# fire DIR DEALER CUSTOMER VEHICLE... : one request per vehicle argument, all
# started together. Saves each status and body as DIR/N.status, DIR/N.json.
fire() {
  local dir=$1 dealer=$2 customer=$3
  shift 3
  mkdir -p "$dir"
  local i=0
  for vehicle in "$@"; do
    i=$((i + 1))
    curl -s -o "$dir/$i.json" -w '%{http_code}' -X POST "$API/v1/appointments" \
      -H 'Content-Type: application/json' -H "X-Request-ID: race-$i" \
      -d "{\"dealership_id\":\"$dealer\",\"customer_id\":\"$customer\",\"vehicle_id\":\"$vehicle\",\"service_type_id\":\"$OIL\",\"start_time\":\"$START\"}" \
      >"$dir/$i.status" &
  done
  wait
}

# report DIR LABEL... : prints one line per request (in request order) and
# sets BOOKED and REFUSED.
report() {
  local dir=$1
  shift
  BOOKED=0 REFUSED=0
  printf '  %s%-4s %-24s %-14s %s%s\n' "$D" "#" "request" "answer" "result" "$X"
  local i=0
  for label in "$@"; do
    i=$((i + 1))
    local status result
    status=$(cat "$dir/$i.status")
    if [ "$status" = 201 ]; then
      BOOKED=$((BOOKED + 1))
      result=$(jq -r '"booked: " + .technician.name + ", " + .service_bay.name' "$dir/$i.json")
      printf '  %-4s %-24s %s%-14s %s%s\n' "$(printf '%02d' "$i")" "$label" "$G" "201 Created" "$result" "$X"
    else
      REFUSED=$((REFUSED + 1))
      result=$(jq -r '"refused: " + (.code // "?")' "$dir/$i.json" 2>/dev/null || echo "refused")
      local word=Conflict
      [ "$status" = 409 ] || word=Error
      printf '  %-4s %-24s %s%-14s %s%s\n' "$(printf '%02d' "$i")" "$label" "$R" "$status $word" "$result" "$X"
    fi
  done
}

# stored DEALER JQ_FILTER : runs the filter over the confirmed appointments
# that start at START at that dealership.
stored() {
  curl -s "$API/v1/dealerships/$1/appointments?date=$DATE&status=confirmed" |
    jq -r --arg s "$START" "[.appointments[] | select(.start_time == \$s)] | $2"
}

already_run() {
  printf '%s%sThese cars were already booked by an earlier run.%s Reset first (docker compose down -v, then API_PORT=8090 make run), or pick another day: DATE=2030-01-16 make race\n' "$B" "$R" "$X"
  exit 1
}

scenario_same_car() {
  local dealer=d1000000-0000-0000-0000-000000000001
  local jane=c1000000-0000-0000-0000-000000000001
  local golf=f1000000-0000-0000-0000-000000000001
  local car labels=() cars=()
  car=$(car_name "$jane" "$golf")
  for _ in $(seq 20); do cars+=("$golf"); labels+=("Jane, $car"); done

  printf '\n%sScenario 1: the same car, 20 booking requests at the same moment%s\n' "$B" "$X"
  printf '%s  %s, oil change, %s 10:00. A car can only be in one place at a time.%s\n\n' "$D" "$(dealer_name "$dealer")" "$DATE" "$X"
  fire "$out/s1" "$dealer" "$jane" "${cars[@]}"
  report "$out/s1" "${labels[@]}"

  local saved
  saved=$(stored "$dealer" "map(select(.vehicle_id == \"$golf\")) | length")
  printf '\n%sResult:%s %d booked, %d refused. Appointments saved for this car at 10:00: %s\n' "$B" "$X" "$BOOKED" "$REFUSED" "$saved"
  if [ "$BOOKED" -eq 1 ] && [ "$saved" -eq 1 ]; then
    printf '%s%sExactly one booking. No double booking.%s\n' "$B" "$G" "$X"
  elif [ "$BOOKED" -eq 0 ] && [ "$saved" -ge 1 ]; then
    already_run
  else
    printf '%s%sExpected exactly one booking.%s\n' "$B" "$R" "$X"
    exit 1
  fi
}

scenario_capacity() {
  local dealer=d1000000-0000-0000-0000-000000000002
  local fleet=c1000000-0000-0000-0000-000000000003
  local cars=() labels=()
  while IFS=$'\t' read -r id name; do
    cars+=("$id")
    labels+=("$name")
  done < <(curl -s "$API/v1/customers/$fleet/vehicles" | jq -r '.vehicles[] | [.id, .make + " " + .model] | @tsv')

  printf '\n%sScenario 2: %d different cars at the same moment, but only 3 technicians and 3 bays%s\n' "$B" "${#cars[@]}" "$X"
  printf '%s  Northwind Leasing books its whole fleet at %s, oil change, %s 10:00.%s\n' "$D" "$(dealer_name "$dealer")" "$DATE" "$X"
  printf '%s  Technicians: Dan, Eva, Finn. Bays: Bay 1, Bay 2, Bay 3.%s\n\n' "$D" "$X"
  fire "$out/s2" "$dealer" "$fleet" "${cars[@]}"
  report "$out/s2" "${labels[@]}"

  local saved techs bays
  saved=$(stored "$dealer" 'length')
  techs=$(stored "$dealer" 'map(.technician.id) | unique | length')
  bays=$(stored "$dealer" 'map(.service_bay.id) | unique | length')
  printf '\n%sResult:%s %d booked, %d refused. Saved at 10:00: %s appointments, %s different technicians, %s different bays.\n' \
    "$B" "$X" "$BOOKED" "$REFUSED" "$saved" "$techs" "$bays"
  if [ "$BOOKED" -eq 3 ] && [ "$saved" -eq 3 ] && [ "$techs" -eq 3 ] && [ "$bays" -eq 3 ]; then
    printf '%s%sAll 3 free places were booked, and nobody was double-booked.%s\n' "$B" "$G" "$X"
  elif [ "$BOOKED" -eq 0 ] && [ "$saved" -ge 3 ]; then
    already_run
  else
    printf '%s%sExpected exactly 3 bookings with 3 different technicians and bays.%s\n' "$B" "$R" "$X"
    exit 1
  fi
}

case "${SCENARIO:-all}" in
  1) scenario_same_car ;;
  2) scenario_capacity ;;
  *) scenario_same_car; scenario_capacity ;;
esac
