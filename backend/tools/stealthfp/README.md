# stealthfp — stealth-proxy fingerprint verifier

Checks that mediastorm's usenet stealth proxy still presents the TLS/HTTP
fingerprint of a real **Prowlarr** (search/caps) and **Radarr** (NZB grab)
stack. It is the verification tool of the `chore-stealth-proxy-refresh` skill;
see that skill and [`../stealthproxy/README.md`](../stealthproxy/README.md) for
the fingerprint background (JA4 / JA4H / Akamai HTTP/2).

`golden.json` holds the reference fingerprint captured from a real instance. The grab leg is the exception until a real TLS grab is captured: its JA4/Akamai are the shared Servarr runtime's, its JA4H header set comes from a plain-HTTP capture of a real Radarr grab.
`stealthfp` drives the two legs mediastorm routes — a Newznab search and an NZB
grab — through the running proxy to a fingerprint **reflector**, reads back the
observed fingerprint, and compares against golden.

The reflector is reached **only through the proxy** (via the `X-FP-Upstream`
header), so what it fingerprints is the proxy's handshake, never mediastorm's
own Go client.

## What it compares

| | Produced by | Match |
|---|---|---|
| JA4 (TLS ClientHello) | the proxy's OpenSSL 3.5.x | exact; golden's `ja4Resumed` is accepted too (a resumed session adds `pre_shared_key`, as the real stack does on later connections) |
| JA4H (HTTP header shape) | the proxy's header order per leg | prefix (first two segments; the cookie segments are zeros for a cookieless client). Computed from the echoed headers when the reflector reports none — tls.peet.ws doesn't |
| Akamai HTTP/2 | the proxy's .NET `SocketsHttpHandler` | exact, when golden pins it |
| User-Agent | the proxy's identity per leg | Prowlarr on searches, Radarr on grabs; the OS on golden's `userAgentOS` release line (`alpine 3.24.x`), because that OS ships the OpenSSL behind the JA4 |

## Use

A reflector is any service that answers an HTTP/2 request with JSON describing
the client fingerprint (e.g. `https://tls.peet.ws/api/all`). Field names differ
between reflectors, so the JSON paths are flags with peet.ws defaults
(`-ja4-path`, `-ja4h-path`, `-akamai-path`, `-ua-path`).

```sh
# Live: a proxy you started yourself (FP_ALLOWED_HOSTS must allow the reflector;
# mediastorm's managed proxy refuses it with 403, use verify-live.sh for that)
go run ./tools/stealthfp verify -proxy http://127.0.0.1:8191 -reflector https://tls.peet.ws

# Offline: compare two previously captured reflector responses
go run ./tools/stealthfp verify -search search.json -grab grab.json

# Capture the proxy's two legs to files
go run ./tools/stealthfp capture -proxy http://127.0.0.1:8191 -reflector https://tls.peet.ws -out .
```

Exit status: `0` all match, `1` drift (details printed), `2` usage/I-O error.
No cgo; runs anywhere Go is installed. It changes no repository file except
`golden.json`, and only on `update-golden`. The scripts below write their
captures to `backend/stealthfp-*/` (ignored by git and Docker): raw reflector
answers contain your public IP, so don't commit them; the test fixtures are
trimmed copies.

## The proxy, live

`sh tools/stealthfp/verify-live.sh [out-dir]` (from `backend/`, needs Docker)
builds the proxy's stages straight from `backend/Dockerfile`, runs it as the
mediastorm image does (bundled OpenSSL via `LD_LIBRARY_PATH`) on
127.0.0.1:8191 and runs verify twice against tls.peet.ws. The proxy keeps one
pooled connection, so new handshakes only happen because the reflector closes
connections; the script fails unless run 2 resumed the TLS session
(`pre_shared_key`), as the real stack does. It prints the libssl/libcrypto the
proxy loaded and their OpenSSL version.

## The real reference

`sh tools/stealthfp/reference.sh [prowlarr|radarr] [out-dir]` (from
`backend/`, needs Docker) starts the LinuxServer.io image in a throwaway
container and prints what the proxy has to match: OS release, `libssl3`, app
version and .NET runtime of the image, the exact request an indexer receives (User-Agent,
header order), and the fingerprint of that request. For the last part it tests
the reflector as a Newznab indexer (dummy API key): the response fails to parse
as Newznab, the debug log keeps it, and `stealthfp from-arr-log` extracts it to
`real-1.json`, `real-2.json`, … (the first is a full handshake, later ones
resume the session). It removes its containers afterwards.

An indexer test is a caps request triggered through the API, so it captures
the **search** leg's shape. The grab leg is not covered: Radarr's automatic
grabs (RSS, automatic search) send user-agent and accept-encoding only, grabs
clicked in the UI add traceparent - the proxy follows the automatic ones. To
recheck, give a real Radarr a Usenet Blackhole client and a local fake indexer
whose release links to a capture listener, and run an automatic search.

## Updating golden

Golden is a recorded oracle: capture it from a **real** Prowlarr/Radarr, never
from the proxy (that would compare the proxy against itself).

```sh
go run ./tools/stealthfp update-golden -search ref/real-1.json,ref/real-2.json \
  -label "search: real Prowlarr 3.1.0.5799 indexer test (LSIO alpine 3.24.4, OpenSSL 3.5.10), <date>; grab: kept"
```

Each leg takes a comma-separated list of captures: the full handshake sets JA4,
JA4H and Akamai, a resumed one `ja4Resumed`. A leg without captures keeps its
golden values; `userAgentOS` comes from the captures' User-Agent. Say in the
label where each leg came from.

`update-golden` takes only reflector captures over TLS (every capture needs a
JA4). A plain-HTTP capture of a real Radarr grab, which is where the grab
leg's header set comes from, has no JA4, so the grab leg's `ja4hPrefix` is
edited in `golden.json` by hand: compute it from the captured header order
(HTTP/2, lowercase names, cookieless) and note the source in the label.
