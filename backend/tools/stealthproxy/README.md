# Usenet stealth proxy

An **optional** compatibility proxy that makes mediastorm's usenet indexer
traffic present the same client fingerprint as a Prowlarr → Radarr chain
instead of mediastorm's own Go HTTP client. It is **off by default** and only
touches indexers you explicitly opt in.

Some private usenet indexers profile the client beyond the `User-Agent`: TLS
handshake (JA3/JA4), HTTP/2 SETTINGS/Akamai fingerprint, header order, and
Newznab query-parameter order. Go's `crypto/tls` and `net/http` cannot
reproduce the fingerprint of Prowlarr/Radarr, which are .NET-on-Alpine using
OpenSSL. A proxy running on that **same runtime** (.NET 10, OpenSSL 3.5.x)
reproduces the TLS and HTTP/2 layers automatically; this small program only has
to match the headers and query shape, which it does byte-for-byte.

## How the feature works

```
mediastorm (Go)  --http-->  stealth proxy  --https-->  real indexer
   plaintext,              rewrites to the           Prowlarr profile for
   localhost               Prowlarr/Radarr           searches + caps,
                           client profile            Radarr profile for NZB grabs
```

mediastorm routes two legs through the proxy — the Newznab **search/caps**
request and the **NZB grab** — passing the real indexer origin in an
`X-FP-Upstream` header. The proxy forwards to that origin with the matching
profile. Each leg is routed by mediastorm independently, so the proxy does
**not** need its RSS link-rewriting (`FP_PUBLIC_BASE` stays unset).

The Go side lives in `backend/internal/stealthproxy` (`Rewrite` + the
`X-FP-Upstream` contract, plus the process `Manager`) and is wired into indexer
search (`services/indexer`), NZB fetch (`internal/nzbfetch`), playback, and the
usenet service.

### Kill switch (fail-closed)

An indexer opted into stealth routing **never** connects directly. If its
request cannot be routed through the proxy — the proxy is down, unreachable, or
the endpoint is misconfigured — the search or grab **fails** instead of leaking
mediastorm's own fingerprint. There is no silent fallback to a direct
connection.

### Managed lifecycle (no process when disabled)

mediastorm owns the proxy process (like the iroh helper). It runs the bundled
proxy **only while the feature is enabled** — i.e. at least one indexer is opted
in and the endpoint is loopback — and stops it otherwise. When the feature is
off, no proxy process exists. A reconcile loop also relaunches the proxy if it
crashes while still enabled. In a plain image without the bundled binary the
manager is a no-op, and opted-in indexers simply fail closed.

## Enabling it

The **per-indexer** *Route through stealth proxy* checkbox
(`indexers[].stealthProxy`) is the master switch. Ticking it on any indexer:

- makes mediastorm start the built-in proxy automatically, and
- routes that indexer's search + NZB-grab traffic through it (fail-closed).

`usenetStealth.proxyUrl` is an **optional** advanced override. Leave it empty to
use the built-in managed proxy on loopback (default `http://127.0.0.1:8191`).
Set it to a **remote** URL to route through your own external proxy instead — in
which case mediastorm does not run a local proxy process.

The admin indexer **Test** button honours the same toggle (also fail-closed), so
a test hits the indexer through the proxy exactly as live traffic will.

In `settings.json` (just the checkbox; no URL needed for the built-in proxy):

```json
{
  "indexers": [
    { "name": "Fingerprinting Indexer", "stealthProxy": true },
    { "name": "Other Indexer" }
  ]
}
```

No restart or migration is involved — the fields live in `settings.json`, not
the database, and the reconcile loop picks up the toggle within seconds.

## Running the proxy

In the combined deploy image mediastorm launches the proxy itself; you do not
run it by hand. It sets `LD_LIBRARY_PATH` (bundled OpenSSL 3.5.x) and
`FP_LISTEN=http://127.0.0.1:8191/`. Discovery/overrides:

| env | default | meaning |
|-----|---------|---------|
| `MEDIASTORM_STEALTH_PROXY_DIR` | `/opt/stealthproxy` | dir holding `fpproxy` + `openssl35/` |
| `MEDIASTORM_STEALTH_PROXY_LD`  | `<dir>/openssl35`  | `LD_LIBRARY_PATH` for the proxy process |
| `MEDIASTORM_STEALTH_PROXY_URL` | `http://127.0.0.1:8191` | managed endpoint (listen + routing default) |

The proxy binary itself still reads `FP_LISTEN`, `FP_UPSTREAM` (empty →
per-request via `X-FP-Upstream`), `FP_PROWLARR_UA`, `FP_RADARR_UA` and
`FP_PUBLIC_BASE` (left unset — mediastorm routes each leg itself) and `FP_ALLOWED_HOSTS` (comma-separated upstream hosts it may forward to; mediastorm sets it to the opted-in indexers, empty = unrestricted). To run the
standalone image by hand for testing:

```sh
docker build -t stealthproxy:test .
docker run --rm -e FP_LISTEN=http://+:8191/ -p 8191:8191 stealthproxy:test
```

## Packaging

The proxy ships **inside the standard mediastorm image** — it is part of
`backend/Dockerfile`, not a separate build. Two builder stages
(`stealthproxy-build`, `stealthproxy-ossl`) produce the self-contained binary and
its OpenSSL, and the final stage copies them to `/opt/stealthproxy` and sets
`MEDIASTORM_STEALTH_PROXY_DIR`. The source lives under `backend/tools/stealthproxy/`
so it is in the normal build context (and the `git archive HEAD backend web`
deploy archive). No sidecar, no separate image, no entrypoint wrapper: the base
image's `./mediastorm` stays PID 1 and supervises the proxy process.

Two things the image handles:

### 1. OpenSSL 3.5.x for the proxy

The TLS ClientHello — and therefore JA3/JA4 — is produced by whatever `libssl`
the proxy's .NET process loads at runtime. mediastorm's image is
`debian:bookworm-slim`, which ships **libssl3 = OpenSSL 3.0.x**. Prowlarr runs
**OpenSSL 3.5.x**. Running the proxy against bookworm's 3.0.x would give a
*different* JA4 and defeat the purpose.

So the deploy image bundles glibc OpenSSL 3.5.x libraries and mediastorm starts
the proxy process (only) against them via `LD_LIBRARY_PATH`. mediastorm's own Go
process keeps using the system libssl; `LD_LIBRARY_PATH` is per-process.

**Build OpenSSL 3.5.x from source on bookworm — do not copy prebuilt libs from a
newer Debian.** Debian trixie's OpenSSL 3.5.9 is linked against glibc 2.38, but
`debian:bookworm-slim` ships glibc 2.36, so the trixie `libssl.so.3` fails to
load (`version 'GLIBC_2.38' not found`). Building from source against bookworm's
glibc avoids that.

> **Verified (local, debian:bookworm-slim + OpenSSL 3.5.9 built from source,
> loaded only by the proxy via `LD_LIBRARY_PATH` while the system libssl stayed
> 3.0.x):** the proxy's fingerprint is byte-identical to the real stack —
> search JA4 `t13d1113h2_c5d436628c5c_2bdf419a9709`, JA4H
> `ge20nn040000_c076be715af6_…`, Akamai H2 `2:0;4:65535|67043329|0|m,s,a,p`
> (= Prowlarr), and NZB-grab JA4H `ge20nn020000_fb4f949fd323_…` (= Radarr).
> Re-run this check once if the OpenSSL 3.5.x minor or the .NET base is bumped.
>
> **Reference (2026-12-09):** real Prowlarr 3.1.0.5799 and Radarr 7.0.3.10918
> from the LinuxServer.io images (alpine 3.24.4, OpenSSL 3.5.10, .NET 10)
> present the JA4, search JA4H and Akamai H2 above on a first connection. They
> identify as `Prowlarr/3.1.0.5799 (alpine 3.24.4)` /
> `Radarr/7.0.3.10918 (alpine 3.24.4)` and resume TLS sessions on later
> connections (JA4 `t13d1114h2_c5d436628c5c_ad30a7ab7733`, `pre_shared_key`).
> Radarr's automatic grabs send user-agent and accept-encoding only; grabs
> clicked in the UI add traceparent. The proxy, built from this Dockerfile's
> stages with the OpenSSL 3.5.10 pin, matches on both legs and resumes sessions
> the same way (`tools/stealthfp/verify-live.sh`; `reference.sh` repeats the
> real captures).

### 2. Self-contained .NET

The proxy is published self-contained (`dotnet publish --self-contained`,
cross-published per `TARGETARCH` from the native builder) so the image needs no
.NET runtime of its own — only the publish output plus the OpenSSL 3.5.x libs are
copied in. The final stage of `backend/Dockerfile`:

```dockerfile
COPY --from=stealthproxy-build --chown=root:root --chmod=0755 /out /opt/stealthproxy
COPY --from=stealthproxy-ossl /opt/ossl35/lib/libssl.so.3 /opt/ossl35/lib/libcrypto.so.3 \
     /opt/stealthproxy/openssl35/
ENV MEDIASTORM_STEALTH_PROXY_DIR=/opt/stealthproxy
```

mediastorm launches the proxy with `LD_LIBRARY_PATH=/opt/stealthproxy/openssl35`
only while the feature is enabled.

Verified end-to-end by building a mediastorm image with these stages and running
it against Postgres: mediastorm came up healthy as PID 1; opting an indexer in
made the reconcile loop start the proxy bound to `127.0.0.1:8191` only, loading
the bundled OpenSSL (3.5.9 at the time; system libssl3 3.0.x was never mapped into it) and
completing a real TLS handshake; opting out stopped it; killing it relaunched it.

Just tick the indexers that need it — no URL required. Nothing is exposed outside
the container; the proxy listens on localhost only.
