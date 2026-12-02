#!/usr/bin/env bash
# Race demo against a running API (make run): 20 identical booking requests
# for the same car and time, sent at the same moment, without an
# Idempotency-Key. Exactly one may be booked; the others must be refused, and
# the dealership's day must then show exactly one appointment for that car.
# Exits non-zero otherwise, so CI can run it too.
# Works once per clean start (docker compose down -v), or pass another
# date: DATE=2030-01-16 make race.
# Requires: curl, jq.
set -euo pipefail

API=${API:-http://localhost:${API_PORT:-8080}}
DATE=${DATE:-2030-01-09}
N=${N:-20}
DEALER=d1000000-0000-0000-0000-000000000001
JANE=c1000000-0000-0000-0000-000000000001
COROLLA=f1000000-0000-0000-0000-000000000001
OIL=a1000000-0000-0000-0000-000000000001
START="${DATE}T10:00:00Z"

if [ -t 1 ]; then G=$'\e[32m'; R=$'\e[31m'; B=$'\e[1m'; D=$'\e[2m'; X=$'\e[0m'; else G= R= B= D= X=; fi

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

printf '%sSending %d booking requests at the same moment:%s\n' "$B" "$N" "$X"
printf '%s  same customer (Jane), same car (Toyota Corolla), oil change, %s 10:00%s\n\n' "$D" "$DATE" "$X"

body="{\"dealership_id\":\"$DEALER\",\"customer_id\":\"$JANE\",\"vehicle_id\":\"$COROLLA\",\"service_type_id\":\"$OIL\",\"start_time\":\"$START\"}"
for i in $(seq "$N"); do
  curl -s -o "$out/$i.json" -w '%{http_code}' -X POST "$API/v1/appointments" \
    -H 'Content-Type: application/json' -H "X-Request-ID: race-$i" -d "$body" >"$out/$i.status" &
done
wait

booked=0 refused=0
for i in $(seq "$N"); do
  status=$(cat "$out/$i.status")
  if [ "$status" = 201 ]; then
    booked=$((booked + 1))
    jq -r '"  201 Created   booked:  " + .technician.name + ", " + .service_bay.name' "$out/$i.json" 2>/dev/null \
      || echo "  201 Created"
  else
    refused=$((refused + 1))
    code=$(jq -r '.code // "?"' "$out/$i.json" 2>/dev/null || echo "?")
    printf '%s\t%s\n' "$status" "$code" >>"$out/refused"
  fi
done
if [ -s "$out/refused" ]; then
  sort "$out/refused" | uniq -c | while read -r count status code; do
    printf '  %s %-10srefused: %s  (x%d)\n' "$status" "$( [ "$status" = 409 ] && echo Conflict || echo)" "$code" "$count"
  done
fi

# Ask the API what was actually stored for that car at that time.
stored=$(curl -s "$API/v1/dealerships/$DEALER/appointments?date=$DATE&status=confirmed" |
  jq --arg v "$COROLLA" --arg s "$START" '[.appointments[] | select(.vehicle_id == $v and .start_time == $s)] | length')

printf '\n%sResult:%s %d booked, %d refused. Confirmed appointments stored for this car at 10:00: %s\n' "$B" "$X" "$booked" "$refused" "$stored"
if [ "$booked" -eq 1 ] && [ "$stored" -eq 1 ]; then
  printf '%s%sExactly one booking. No double booking.%s\n' "$B" "$G" "$X"
elif [ "$booked" -eq 0 ] && [ "$stored" -eq 1 ]; then
  printf '%s%sThis car was already booked by an earlier run.%s Reset first (docker compose down -v, then make run), or pick another day: DATE=2030-01-16 make race\n' "$B" "$R" "$X"
  exit 1
else
  printf '%s%sExpected exactly one booking.%s\n' "$B" "$R" "$X"
  exit 1
fi
