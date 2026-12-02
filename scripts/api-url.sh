# Sourced by smoke.sh and race.sh: sets API to the address of the running API.
# Order: API if given, then API_PORT, then the port Docker Compose published
# for the api container (so "make race" works whatever API_PORT was used for
# "make run"), then the default 8080. Stops with a clear message if nothing
# there answers as this API.
if [ -z "${API:-}" ]; then
  if [ -n "${API_PORT:-}" ]; then
    API=http://localhost:$API_PORT
  elif published=$(docker compose port api 8080 2>/dev/null) && [ -n "$published" ]; then
    API=http://localhost:${published##*:}
  else
    API=http://localhost:8080
  fi
fi
# Read the whole answer first: "curl | grep -q" can fail under pipefail when
# grep stops early and curl gets a broken pipe.
contract=$(curl -s --max-time 3 "$API/openapi.yaml" || true)
if [[ $contract != *"title: Unified Service Scheduler"* ]]; then
  printf '\033[31mThe scheduler API is not answering at %s.\033[0m\n' "$API" >&2
  printf 'Start it first, from the project folder: API_PORT=8090 make run\n' >&2
  exit 1
fi
