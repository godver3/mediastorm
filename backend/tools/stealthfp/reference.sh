#!/bin/sh
# reference.sh - what a real, current Prowlarr or Radarr looks like on the wire.
#
# Starts the LinuxServer.io image (the most common install) in a throwaway
# container and prints what the stealth proxy has to match:
#   - OS release, OpenSSL (libssl3), app version and .NET runtime of the image;
#   - the exact request a Newznab indexer receives (request line, User-Agent,
#     header order), from a local capture listener;
#   - the TLS/HTTP2 fingerprint of that request, by testing the reflector as an
#     indexer and extracting the response from the debug log
#     (stealthfp from-arr-log), written to <out>/real-N.json for update-golden.
# An indexer test is a caps request triggered through the API, i.e. the
# search-leg shape (with traceparent). Grabs are not covered: see README.md and
# the chore-stealth-proxy-refresh skill.
# The indexer requests carry only a dummy API key. Like any fresh install, the
# container also contacts Servarr's own services (update and health checks).
# Containers and network are removed afterwards.
#
# Usage (from backend/): sh tools/stealthfp/reference.sh [prowlarr|radarr] [out-dir] [reflector]
# Needs Docker and Go. Pulls the image if it is not present.
# On Git Bash give out-dir relative or as C:/..., not /c/... (path conversion
# is off so container paths stay intact).
set -eu
[ -f Dockerfile ] && [ -d tools/stealthfp ] || { echo "run this from backend/" >&2; exit 2; }

kind=${1:-prowlarr}
out=${2:-./stealthfp-reference}
reflector=${3:-https://tls.peet.ws}
case $kind in
  prowlarr) port=9696 api=v1 extra='"appProfileId":1,"enable":true,"redirect":true' fields= ;;
  radarr) port=7878 api=v3 extra='"enableRss":true,"enableAutomaticSearch":true,"enableInteractiveSearch":true' fields=',{"name":"categories","value":[2000]}' ;;
  *) echo "usage: reference.sh [prowlarr|radarr] [out-dir] [reflector]" >&2; exit 2 ;;
esac
image=lscr.io/linuxserver/$kind:latest
net=stealthfp-ref-$$
app=$net-$kind
cap=$net-cap
export MSYS_NO_PATHCONV=1 # Git Bash: keep container paths as they are

cleanup() { docker rm -f "$app" "$cap" >/dev/null 2>&1 || true; docker network rm "$net" >/dev/null 2>&1 || true; }
trap cleanup EXIT
trap 'exit 130' INT TERM
case $reflector in *'"'*) echo "reflector must not contain a double quote" >&2; exit 2 ;; esac
mkdir -p "$out"

docker network create "$net" >/dev/null
# Capture listener: prints each request it gets, answers 404.
docker run -d --name "$cap" --network "$net" --entrypoint sh "$image" -c \
  'while true; do printf "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n" | nc -l -p 8080; echo -----; done' >/dev/null
docker run -d --name "$app" --network "$net" -e PUID=1000 -e PGID=1000 "$image" >/dev/null

key= ready=
for _ in $(seq 1 60); do
  key=$(docker exec "$app" sh -c 'grep -o "<ApiKey>[^<]*" /config/config.xml 2>/dev/null | cut -d">" -f2' || true)
  if [ -n "$key" ] && docker exec "$app" curl -fs -o /dev/null -H "X-Api-Key: $key" "localhost:$port/api/$api/system/status"; then ready=1; break; fi
  sleep 2
done
[ -n "$ready" ] || { echo "$kind's API did not come up within two minutes" >&2; exit 1; }

indexer_test() {
  # $3=report: print the answer when the test fails. Both tests normally fail
  # (neither the capture listener nor a reflector is a Newznab indexer); the
  # answer matters when from-arr-log then finds no reflector response.
  code=$(docker exec "$app" curl -s -o /tmp/stealthfp-test.json -w '%{http_code}' -H "X-Api-Key: $key" -H 'Content-Type: application/json' \
    "localhost:$port/api/$api/indexer/test" \
    -d '{"name":"stealthfp","implementation":"Newznab","configContract":"NewznabSettings","protocol":"usenet","priority":25,'"$extra"',"fields":[{"name":"baseUrl","value":"'"$1"'"},{"name":"apiPath","value":"'"$2"'"},{"name":"apiKey","value":"dummykey"}'"$fields"']}') || true
  case $code in
    2*) ;;
    *) if [ -n "${3:-}" ]; then echo "indexer test answered HTTP $code (expected; if from-arr-log fails, this says why):" >&2; docker exec "$app" cat /tmp/stealthfp-test.json >&2 || true; echo >&2; fi ;;
  esac
}

echo "== image"
docker exec "$app" sh -c '. /etc/os-release; echo "os: $ID $VERSION_ID"; apk info -v 2>/dev/null | grep -E "^libssl3-"; grep -h -E "^PackageVersion" /app/*/package_info || true'
docker exec "$app" curl -s -H "X-Api-Key: $key" "localhost:$port/api/$api/system/status" | grep -o '"runtimeVersion": *"[^"]*"' || true

echo "== request an indexer receives"
indexer_test "http://$cap:8080" /api
sleep 1
docker logs "$cap" 2>&1 | sed -n '1,/^-----$/p'

echo "== fingerprint via $reflector"
indexer_test "$reflector" /api/all report
# NLog writes the debug log asynchronously: wait for the reflector's answer
# (a logged ContentSample carrying a JA4, as from-arr-log looks for).
logged=
for _ in $(seq 1 30); do
  if docker exec "$app" grep -q '"ja4"' "/config/logs/$kind.debug.txt" 2>/dev/null; then logged=1; break; fi
  sleep 1
done
[ -n "$logged" ] || echo "warning: no reflector answer in the $kind debug log after 30 s; from-arr-log will likely fail" >&2
docker cp "$app:/config/logs/$kind.debug.txt" "$out/$kind.debug.txt" >/dev/null
go run ./tools/stealthfp from-arr-log -log "$out/$kind.debug.txt" -out "$out"
