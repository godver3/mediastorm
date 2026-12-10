#!/bin/sh
# verify-live.sh - run the stealth proxy as the mediastorm image ships it and
# verify its fingerprint against golden.json.
#
# Builds the proxy's two stages straight from backend/Dockerfile
# (stealthproxy-build: the self-contained .NET publish; stealthproxy-ossl:
# OpenSSL 3.5.x from source), puts them on the final stage's base exactly as
# that stage does (/opt/stealthproxy, LD_LIBRARY_PATH to the bundled OpenSSL),
# starts the proxy on 127.0.0.1:<port> and runs stealthfp verify twice. The
# proxy keeps one pooled connection, so new handshakes happen only when the
# reflector closes connections (tls.peet.ws does): run 2 should then show a
# resumed session like the real stack. If no capture of run 2 offered
# pre_shared_key the resumption check is inconclusive (the reflector may have
# kept the connection open, so no new handshake happened) and only a warning
# is printed. Captures go to <out>. Containers are removed afterwards; the
# image stays as build cache.
#
# Usage (from backend/): sh tools/stealthfp/verify-live.sh [out-dir] [reflector] [port]
# Needs Docker and Go. The first build pulls the .NET SDK image and compiles
# OpenSSL (several minutes); later runs use the cache.
# On Git Bash give out-dir relative or as C:/..., not /c/... (path conversion
# is off so container paths stay intact).
# Exit: 0 match, 1 drift, 2 setup failure.
set -eu
[ -f Dockerfile ] && [ -d tools/stealthfp ] || { echo "run this from backend/" >&2; exit 2; }

out=${1:-./stealthfp-live}
reflector=${2:-https://tls.peet.ws}
port=${3:-8191}
name=stealthfp-live-$$
export MSYS_NO_PATHCONV=1 # Git Bash: keep container paths as they are

cleanup() { docker rm -f "$name" >/dev/null 2>&1 || true; }
trap cleanup EXIT
trap 'exit 130' INT TERM
mkdir -p "$out"

# The final stage's base image: the last FROM in the Dockerfile.
base=$(tr -d '\r' < Dockerfile | awk '/^FROM /{for (i = 2; i <= NF; i++) if ($i !~ /^--/) { b = $i; break }} END{print b}')
[ -n "$base" ] || { echo "no FROM found in backend/Dockerfile" >&2; exit 2; }

# Append a stage to the real Dockerfile, so the proxy stages resolve as stages
# (with any buildx driver) and only what the new stage needs gets built.
{
  tr -d '\r' < Dockerfile
  cat <<EOF

FROM $base AS stealthfp-live
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends ca-certificates >/dev/null && rm -rf /var/lib/apt/lists/*
COPY --from=stealthproxy-build /out /opt/stealthproxy
COPY --from=stealthproxy-ossl /opt/ossl35/lib/libssl.so.3 /opt/ossl35/lib/libcrypto.so.3 /opt/stealthproxy/openssl35/
ENV LD_LIBRARY_PATH=/opt/stealthproxy/openssl35 FP_LISTEN=http://+:8191/
ENTRYPOINT ["/opt/stealthproxy/fpproxy"]
EOF
} | docker build -q --target stealthfp-live -t stealthfp-live-proxy -f - .. >/dev/null \
  || { echo "image build failed" >&2; exit 2; }

go build -o "$out/stealthfp" ./tools/stealthfp || exit 2
sfp=$out/stealthfp

docker run -d --name "$name" -p "127.0.0.1:$port:8191" stealthfp-live-proxy >/dev/null || exit 2
ready=
for _ in $(seq 1 30); do
  if docker logs "$name" 2>&1 | grep -q listening; then ready=1; break; fi
  sleep 1
done
[ -n "$ready" ] || { echo "proxy did not start:" >&2; docker logs "$name" >&2 || true; exit 2; }

status=0
for run in 1 2; do
  echo "== verify run $run"
  "$sfp" capture -proxy "http://127.0.0.1:$port" -reflector "$reflector" -out "$out" >/dev/null || exit 2
  mv "$out/search.json" "$out/search-$run.json" || exit 2
  mv "$out/grab.json" "$out/grab-$run.json" || exit 2
  "$sfp" verify -search "$out/search-$run.json" -grab "$out/grab-$run.json" || status=$?
done

# Raw reflector JSON (tls.peet.ws names extensions "pre_shared_key (41)").
if grep -q '"name": *"pre_shared_key' "$out/search-2.json" "$out/grab-2.json"; then
  echo "== resumption: run 2 resumed the TLS session, like the real stack"
else
  # Not drift: without a new connection there was nothing to resume. A full
  # handshake on a new connection would show here too, so look at run 2.
  echo "== resumption: inconclusive - run 2 shows no pre_shared_key. Either the reflector kept the connection open (no new handshake), or the proxy made a full handshake where the real stack resumes; compare the JA4s of search-2.json/grab-2.json with run 1's" >&2
fi

echo "== OpenSSL the proxy loaded"
docker exec "$name" sh -c 'grep -h -o "/[^ ]*lib\(ssl\|crypto\)[^ ]*" /proc/1/maps | sort -u; grep -a -o -m1 "OpenSSL 3\.[0-9.]*" /opt/stealthproxy/openssl35/libcrypto.so.3' || true
exit $status
