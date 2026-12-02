#!/usr/bin/env bash
# Race demos against the running Docker Compose stack (make run). Each
# scenario sends all its booking requests at the same moment, lists every
# request with its answer, then reads the appointment rows straight from
# PostgreSQL and exits non-zero unless they are exactly right (CI runs all
# three). One scenario per safety layer:
#
#   car       the same car, 20 requests: the exclusion constraint lets 1 win
#   capacity  10 cars, 3 technicians and 3 bays: exactly 3 win, all different
#   retry     the same booking 20 times with one Idempotency-Key: 1 booking,
#             20 answers with the same appointment ID
#
# SCENARIO=car|capacity|retry picks one (make race-car, race-capacity,
# race-retry); default is all three. They book Wednesday 2030-01-09, so they
# work once per clean start (docker compose down -v), or pass another
# Wednesday: DATE=2030-01-16 make race.
# Requires: curl, jq, docker compose. Works with bash 3.2 (macOS).
set -euo pipefail

source "$(dirname "$0")/api-url.sh"
DATE=${DATE:-2030-01-09}
START="${DATE}T10:00:00Z"
OIL=a1000000-0000-0000-0000-000000000001
BRISTOL=d1000000-0000-0000-0000-000000000001
MANCHESTER=d1000000-0000-0000-0000-000000000002

if [ -t 1 ]; then G=$'\e[32m'; R=$'\e[31m'; B=$'\e[1m'; D=$'\e[2m'; X=$'\e[0m'; else G= R= B= D= X=; fi

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

psql_db() { docker compose exec -T db psql -U scheduler -d scheduler -v ON_ERROR_STOP=1 "$@"; }
car_name() { curl -s "$API/v1/customers/$1/vehicles" | jq -r --arg id "$2" '.vehicles[] | select(.id == $id) | .make + " " + .model'; }

# fire DIR DEALER CUSTOMER KEY VEHICLE... : one request per vehicle, all
# started together. KEY "" means no Idempotency-Key. Saves DIR/N.status,
# DIR/N.json and DIR/N.headers.
fire() {
  local dir=$1 dealer=$2 customer=$3 key=$4
  shift 4
  mkdir -p "$dir"
  local i=0 extra=()
  [ -n "$key" ] && extra=(-H "Idempotency-Key: $key")
  for vehicle in "$@"; do
    i=$((i + 1))
    curl -s -o "$dir/$i.json" -D "$dir/$i.headers" -w '%{http_code}' -X POST "$API/v1/appointments" \
      -H 'Content-Type: application/json' -H "X-Request-ID: race-$i" \
      ${extra[@]+"${extra[@]}"} \
      -d "{\"dealership_id\":\"$dealer\",\"customer_id\":\"$customer\",\"vehicle_id\":\"$vehicle\",\"service_type_id\":\"$OIL\",\"start_time\":\"$START\"}" \
      >"$dir/$i.status" &
  done
  wait
}

header() { printf '  %s%-4s %-22s %-14s %s%s\n' "$D" "#" "request" "answer" "result" "$X"; }
line() { # number label colour answer result
  printf '  %-4s %-22s %s%-14s %s%s\n' "$(printf '%02d' "$1")" "$2" "$3" "$4" "$5" "$X"
}

# report DIR LABEL... : one line per request, in request order; sets BOOKED
# and REFUSED.
report() {
  local dir=$1
  shift
  BOOKED=0 REFUSED=0
  header
  local i=0 status result
  for label in "$@"; do
    i=$((i + 1))
    status=$(cat "$dir/$i.status")
    if [ "$status" = 201 ]; then
      BOOKED=$((BOOKED + 1))
      result=$(jq -r '"booked: " + .technician.name + ", " + .service_bay.name' "$dir/$i.json")
      line "$i" "$label" "$G" "201 Created" "$result"
    else
      REFUSED=$((REFUSED + 1))
      result=$(jq -r '"refused: " + (.code // "?")' "$dir/$i.json" 2>/dev/null || echo "refused")
      line "$i" "$label" "$R" "$status Conflict" "$result"
    fi
  done
}

# The rows as PostgreSQL stores them: confirmed appointments at START at the
# dealership, optionally only for some vehicles (a SQL condition on a.*).
WHERE_BASE="a.dealership_id = '%s' AND lower(a.slot) = '$START' AND a.status = 'confirmed'"
db_rows() { # dealer [extra-condition]
  local where
  where=$(printf "$WHERE_BASE" "$1")${2:+ AND $2}
  printf '\n%sStraight from PostgreSQL%s %s(table appointment)%s\n' "$B" "$X" "$D" "$X"
  psql_db -P pager=off -P footer=on -c "
    SELECT left(a.id::text, 8) AS appointment,
           to_char(lower(a.slot) AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI') AS start_utc,
           v.make || ' ' || v.model AS car, t.name AS technician, b.name AS bay, a.status
    FROM appointment a
    JOIN vehicle v ON v.id = a.vehicle_id
    JOIN technician t ON t.id = a.technician_id
    JOIN service_bay b ON b.id = a.bay_id
    WHERE $where
    ORDER BY b.name" | sed 's/^/  /'
}
db_count() { # dealer select-expression [extra-condition]
  local where
  where=$(printf "$WHERE_BASE" "$1")${3:+ AND $3}
  psql_db -tA -c "SELECT $2 FROM appointment a WHERE $where"
}

already_run() {
  printf '%s%sThese cars were already booked by an earlier run.%s Reset first (docker compose down -v, then API_PORT=8090 make run), or pick another day: DATE=2030-01-16 make race\n' "$B" "$R" "$X"
  exit 1
}

scenario_car() {
  local jane=c1000000-0000-0000-0000-000000000001 golf=f1000000-0000-0000-0000-000000000001
  local car cars=() labels=() n
  car=$(car_name "$jane" "$golf")
  for n in $(seq 20); do cars[n]=$golf; labels[n]="Jane, $car"; done

  printf '\n%sScenario 1: the same car, 20 booking requests at the same moment%s\n' "$B" "$X"
  printf '%s  Keyloop Motors Bristol, oil change, %s 10:00. A car can only be in one place at a time.%s\n\n' "$D" "$DATE" "$X"
  fire "$out/car" "$BRISTOL" "$jane" "" "${cars[@]}"
  report "$out/car" "${labels[@]}"
  db_rows "$BRISTOL" "a.vehicle_id = '$golf'"

  local saved
  saved=$(db_count "$BRISTOL" "count(*)" "a.vehicle_id = '$golf'")
  printf '%sResult:%s %d booked, %d refused, %s row in the database.\n' "$B" "$X" "$BOOKED" "$REFUSED" "$saved"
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
  local fleet=c1000000-0000-0000-0000-000000000003
  local cars=() labels=() id name
  while IFS=$'\t' read -r id name; do
    cars[${#cars[@]}]=$id
    labels[${#labels[@]}]=$name
  done < <(curl -s "$API/v1/customers/$fleet/vehicles" | jq -r '.vehicles[] | [.id, .make + " " + .model] | @tsv')

  printf '\n%sScenario 2: %d different cars at the same moment, but only 3 technicians and 3 bays%s\n' "$B" "${#cars[@]}" "$X"
  printf '%s  Northwind Leasing books its whole fleet at Keyloop Motors Manchester, oil change, %s 10:00.%s\n' "$D" "$DATE" "$X"
  printf '%s  Technicians: Dan, Eva, Finn. Bays: Bay 1, Bay 2, Bay 3.%s\n\n' "$D" "$X"
  fire "$out/capacity" "$MANCHESTER" "$fleet" "" "${cars[@]}"
  report "$out/capacity" "${labels[@]}"
  db_rows "$MANCHESTER"

  local saved techs bays
  saved=$(db_count "$MANCHESTER" "count(*)")
  techs=$(db_count "$MANCHESTER" "count(DISTINCT a.technician_id)")
  bays=$(db_count "$MANCHESTER" "count(DISTINCT a.bay_id)")
  printf '%sResult:%s %d booked, %d refused. In the database: %s rows, %s different technicians, %s different bays.\n' \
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

scenario_retry() {
  local tom=c1000000-0000-0000-0000-000000000002 corolla=f1000000-0000-0000-0000-000000000002
  local key="retry-demo-$DATE" car cars=() n
  car=$(car_name "$tom" "$corolla")
  for n in $(seq 20); do cars[n]=$corolla; done

  printf '\n%sScenario 3: a bad network, the same booking sent 20 times at the same moment%s\n' "$B" "$X"
  printf '%s  Tom, %s, Keyloop Motors Bristol, oil change, %s 10:00, every copy with Idempotency-Key: %s%s\n\n' "$D" "$car" "$DATE" "$key" "$X"
  fire "$out/retry" "$BRISTOL" "$tom" "$key" "${cars[@]}"

  header
  local i status id ids="" new=0 replayed=0 other=0
  for i in $(seq 20); do
    status=$(cat "$out/retry/$i.status")
    if [ "$status" = 201 ]; then
      id=$(jq -r '.id[0:8]' "$out/retry/$i.json")
      ids="$ids $id"
      if grep -qi '^Idempotent-Replayed: true' "$out/retry/$i.headers"; then
        replayed=$((replayed + 1))
        line "$i" "Tom, $car" "$G" "201 Created" "same booking $id (replay)"
      else
        new=$((new + 1))
        line "$i" "Tom, $car" "$G" "201 Created" "new booking $id"
      fi
    else
      other=$((other + 1))
      line "$i" "Tom, $car" "$R" "$status" "$(jq -r '.code // "?"' "$out/retry/$i.json" 2>/dev/null || echo error)"
    fi
  done
  db_rows "$BRISTOL" "a.vehicle_id = '$corolla'"

  local distinct saved
  distinct=$(printf '%s\n' $ids | sort -u | wc -l | tr -d ' ')
  saved=$(db_count "$BRISTOL" "count(*)" "a.vehicle_id = '$corolla'")
  printf '%sResult:%s %d new, %d replays, all with the same appointment ID (%s distinct). %s row in the database.\n' \
    "$B" "$X" "$new" "$replayed" "$distinct" "$saved"
  if [ "$other" -eq 0 ] && [ "$distinct" -eq 1 ] && [ "$saved" -eq 1 ] && [ "$new" -le 1 ]; then
    [ "$new" -eq 0 ] && printf '%s(All 20 replayed a booking made by an earlier run.)%s\n' "$D" "$X"
    printf '%s%sTwenty retries, one booking. Every copy got the same answer.%s\n' "$B" "$G" "$X"
  else
    printf '%s%sExpected one booking and the same answer for every copy.%s\n' "$B" "$R" "$X"
    exit 1
  fi
}

case "${SCENARIO:-all}" in
  car) scenario_car ;;
  capacity) scenario_capacity ;;
  retry) scenario_retry ;;
  all) scenario_car; scenario_capacity; scenario_retry ;;
  *) echo "SCENARIO must be car, capacity, retry or all" >&2; exit 2 ;;
esac
