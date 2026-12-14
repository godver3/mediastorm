---
name: chore-stealth-proxy-refresh
description: Keep mediastorm's usenet stealth proxy presenting a current, coherent Prowlarr/Radarr fingerprint - the User-Agent version strings (backend/config/settings.go DefaultProwlarrUserAgent/DefaultRadarrUserAgent, mirrored in backend/tools/stealthproxy/Program.cs), the TLS/HTTP runtime that produces the JA3/JA4 and Akamai HTTP/2 fingerprint (the .NET base and the OpenSSL 3.5.x pin in backend/Dockerfile's stealthproxy stages), and the request shape (header order, Newznab query order in Program.cs) - checked against real current Prowlarr/Radarr releases, verified with tools/stealthfp, independently reviewed and reported. Use this whenever a new Prowlarr or Radarr release is out, the stealth User-Agent defaults name an outdated version, an opted-in indexer starts rejecting stealth traffic or flags the client, the proxy's .NET or OpenSSL pin is bumped (JA4 can drift), or someone asks whether the stealth proxy still looks like a real arr stack - even if they don't say "fingerprint".
---

# Stealth proxy refresh

mediastorm's optional usenet stealth proxy makes an opted-in indexer's traffic
present the client fingerprint of a **Prowlarr -> Radarr** chain instead of
mediastorm's own Go HTTP client (see
`backend/tools/stealthproxy/README.md`). Three things make it convincing, and
all three drift as the outside world moves while nothing in the repo changes:

- **The User-Agent** it sends - version *and* OS. Prowlarr and Radarr release
  constantly; a default that named a current version when it was written slowly
  names an old one. A fingerprinting indexer that sees a plausible TLS/HTTP
  handshake but a `User-Agent` naming a Prowlarr version from two years ago has
  a tell. The OS part (`(alpine 3.24.4)`) is a tell too: it names the system
  that ships the OpenSSL behind the JA4. The LinuxServer.io images are Alpine
  with OpenSSL 3.5.x - what the proxy loads - while a native Ubuntu 24.04
  install runs OpenSSL 3.0, a different TLS stack (key-share groups at least;
  whether its JA4 differs too was not captured). UA OS and handshake must
  describe the same machine.
- **The TLS/HTTP runtime** that *produces* the handshake. JA3/JA4 come from the
  OpenSSL the proxy loads (pinned `STEALTH_OPENSSL_VERSION` in
  `backend/Dockerfile`), and the Akamai HTTP/2 fingerprint from the .NET
  `SocketsHttpHandler`. Real Prowlarr/Radarr run .NET-on-Alpine with OpenSSL
  3.5.x; if their runtime moves and the proxy's does not (or vice versa), the
  JA4/Akamai the proxy presents no longer matches a real stack.
- **The request shape** - header order (JA4H) and Newznab query-parameter order
  in `Program.cs`. If Prowlarr/Radarr change what they send, the proxy is a
  reimplementation of their *observable* behaviour and has to follow.

The flow is **quick check -> (if needed) refresh -> verify fingerprint ->
review -> report**. The independent review and the fingerprint verification are
part of every refresh, not optional.

**This chore owns the fingerprint-sensitive pins.** `chore-dependency-update`
deliberately does **not** bump the stealthproxy OpenSSL/.NET pins on a currency
or security schedule, because moving them changes JA4/Akamai. They move here,
to *match a real reference stack*, and only with a fingerprint re-verification.

**Licensing.** Prowlarr and Radarr are GPL-3.0. The proxy reproduces their
*observable* request and handshake behaviour; never copy or paraphrase their
source into mediastorm. Reading their source or running an instance to observe
what it sends is fine; the proxy code stays an independent reimplementation.

## Quick check

Cheap, no Docker, no keys; `chore-audit` runs this, and so should you first.
`go run ./tools/chores` (from `backend/`) prints the stealth rows in one pass:

- **Prowlarr UA version** (`config.DefaultProwlarrUserAgent`) vs the latest
  `Prowlarr/Prowlarr` release;
- **Radarr UA version** (`config.DefaultRadarrUserAgent`) vs the latest
  `Radarr/Radarr` release;
- **User-Agent OS vs reference** - the UA's OS against `userAgentOS` in
  `tools/stealthfp/golden.json` (the real instance golden was captured from);
- **proxy TLS runtime** - the OpenSSL pin and .NET base (an info row; "newest"
  is not the target, "matches a real stack" is).

Record `ok` in `CHORES.md` when the UA versions are within the current release
line of each tool (a release or two behind is fine - real installs lag too; far
behind, or a major behind, is `update needed`), the UA OS row says `same`,
**and** nothing says the runtime drifted (no indexer rejections, no deliberate
.NET/OpenSSL bump since the last full run, golden not older than about six
months - base images move their Alpine/OpenSSL line). Otherwise record `update needed` and do the refresh below (if that is
what you were asked to do). The fingerprint itself is only *verified* in a full
run (it needs a running proxy and a reflector); the quick check reasons from
versions.

## 0. Orient

- Project instructions: `CONTRIBUTING.md`, and any `AGENTS.md` / `CLAUDE.md` in
  the repo **and parent folders** (often untracked) - branch, commit, test and
  **deploy** rules there win.
- `backend/tools/stealthproxy/README.md` - how the feature works, the packaging
  (the two `backend/Dockerfile` stages), and the **recorded verified
  fingerprint** (search JA4/JA4H/Akamai = Prowlarr, grab JA4H = Radarr). Read it
  first; this skill is the judgement around it.
- **User-Agent, three copies that move together:**
  - `backend/config/settings.go` - `DefaultProwlarrUserAgent` /
    `DefaultRadarrUserAgent` (the live defaults), and
    `EffectiveProwlarrUserAgent()` / `EffectiveRadarrUserAgent()` (override else
    default). An admin can override per deployment via `usenetStealth.prowlarrUserAgent`
    / `radarrUserAgent`; the defaults are what the vast majority run.
  - `backend/tools/stealthproxy/Program.cs` - the `FP_PROWLARR_UA` /
    `FP_RADARR_UA` fallback literals (and the doc comment at the top). mediastorm
    always passes the config values by env, so these literals are only the
    standalone fallback - but keep them identical to the config defaults so the
    standalone image and the managed one behave the same.
  - `backend/handlers/admin_ui_settings_schema_sources.go` - the `prowlarrUserAgent` / `radarrUserAgent`
    field descriptions name the defaults as examples.
- **Runtime pins that set the fingerprint:**
  - `backend/Dockerfile`, stage `stealthproxy-build`:
    `FROM mcr.microsoft.com/dotnet/sdk:10.0` (the .NET the self-contained binary
    is published on).
  - `backend/Dockerfile`, stage `stealthproxy-ossl`:
    `ARG STEALTH_OPENSSL_VERSION` (3.5.x), built from source on bookworm (the
    comment explains why not a prebuilt lib). This OpenSSL is what the proxy
    loads via `LD_LIBRARY_PATH`; it is what produces JA3/JA4.
  - `backend/tools/stealthproxy/Dockerfile` - the standalone test image
    (`.NET 10 / Alpine 3.24`); keep its runtime in the same family.
- **Request shape:** `backend/tools/stealthproxy/Program.cs` - the Newznab
  parameter `order` array, the per-leg header set and order (search: UA, accept,
  accept-encoding, traceparent; grab: UA, accept-encoding), and the shared
  `SocketsHttpHandler` (ALPN h2+http/1.1, no automatic decompression) that fixes
  the HTTP/2 fingerprint.
- **Verifier:** `backend/tools/stealthfp/` - drives the two legs through the
  proxy to a fingerprint reflector and diffs JA4/JA4H/Akamai and the
  User-Agent against `golden.json`; `verify-live.sh` there runs the proxy as
  the image ships it and verifies it, `reference.sh` captures a real
  LinuxServer.io Prowlarr or Radarr. See its README.
- Not usually touched: `backend/internal/stealthproxy/` (Go `Rewrite` +
  `X-FP-Upstream` contract and the process `Manager`). Its tests must stay green,
  but routing/lifecycle changes belong to the feature, not this chore.

**Where things run:** `tools/stealthfp` and `tools/chores` are plain Go, no cgo
- `go run ./tools/stealthfp ...` and `go test ./tools/stealthfp` work natively.
The full backend suite and any image build use the project's documented Docker
toolchain.

## 1. Find the current reference

Decide what a *real, current* Prowlarr/Radarr stack looks like today - that is
the target, not "the newest commit of everything":

- Latest stable **Prowlarr** and **Radarr** releases (GitHub releases of
  `Prowlarr/Prowlarr` and `Radarr/Radarr`; `go run ./tools/chores` prints them;
  pre-releases don't count).
- **What a real install looks like on the wire.** The LinuxServer.io images are
  what most users run, so they are the reference. From `backend/`:
  `sh tools/stealthfp/reference.sh prowlarr <scratch-dir>` (and `radarr`)
  starts the LinuxServer.io image in a throwaway container (Docker; it pulls
  the image if missing - a download, so get the user's OK first) and prints:
  - the image's OS release, `libssl3`, app version and .NET runtime - the proxy needs the
    **same OpenSSL minor** (3.5.x; patch level doesn't move JA4 - 3.5.9 and
    3.5.10 match) and the UA needs **this OS** on the same release line;
  - the exact request an indexer receives: request line, `User-Agent` as the
    install reports itself, header order and values - compare Prowlarr's with
    the search profile in `Program.cs`;
  - the fingerprint of that request via the reflector, as `real-N.json`
    (a full handshake, then resumed ones) for `stealthfp update-golden`.
  The indexer requests carry only a dummy API key (the fresh install also
  contacts Servarr's update/health services, as any install does).
  Recapture golden's search leg from Prowlarr (the profile the proxy imitates);
  Radarr shares the Servarr HTTP stack and gives the same handshake.
- Whether Prowlarr/Radarr **changed their request shape** since the last full
  run: new default query parameters, a new or reordered header, a changed
  `Accept`. The capture above shows the search shape; the grab leg (`t=get`)
  is not covered by an indexer test. **Two grab shapes are real:** Radarr's
  automatic grabs (RSS, automatic search - the common case, and what the
  proxy sends) carry user-agent and accept-encoding only; grabs clicked in the
  UI also carry traceparent, because .NET adds it only inside a request's
  Activity (observed on Radarr 7.0.3, 2026-12-09). A capture of an interactive
  grab is not drift - don't add traceparent to the grab profile because of
  it. To recheck the automatic grab, give a real Radarr a Usenet Blackhole
  download client, a local fake Newznab indexer whose release links to a
  capture listener (link URLs XML-escaped), a movie, and run an automatic
  search (`MoviesSearch` command). Say what you did.

Write a small table (session scratchpad): item | repo has | real stack today |
drift | note.

## 2. Refresh

- **User-Agent versions.** Set `DefaultProwlarrUserAgent` and
  `DefaultRadarrUserAgent` in `config/settings.go` to the chosen versions with
  the OS suffix exactly as the reference image reports it, and update the
  identical literals and the doc comment in `Program.cs` and the admin-UI
  placeholders in `handlers/admin_ui_settings_schema_sources.go` (`TestUserAgentCopiesAgree` in
  `tools/stealthfp` checks the three copies and the OS against golden). Prefer a real, current release string over a fabricated one;
  keep Prowlarr and Radarr at versions that coexist in a real stack. Don't
  bump just because a newer tag exists if the current string is still realistic
  - fewer moves, fewer tells.
- **Runtime pins**, only to match the reference stack: `STEALTH_OPENSSL_VERSION`
  to the reference's OpenSSL (same minor family), the `.NET` base if the stack
  moved major. Read the OpenSSL release notes for ClientHello-affecting changes
  (cipher/extension defaults, group order) - those move JA4. A bump here
  **requires** step 3 and a golden recapture from a real instance.
- **Request shape**, if step 1 found a change: adjust the header set/order or the
  `order` array in `Program.cs` to match what the real tool now sends. Match the
  real request exactly rather than what seems reasonable.
- One commit per theme, per the project's commit rules.

## 3. Verify the fingerprint

Tests prove the Go wiring; only a real handshake proves the fingerprint.

- `sh tools/stealthfp/verify-live.sh <scratch-dir>` (from `backend/`) builds
  the proxy's stages straight from `backend/Dockerfile`, runs it as the
  mediastorm image does (bundled OpenSSL via `LD_LIBRARY_PATH`) and runs the
  verify below twice. The standalone `tools/stealthproxy/Dockerfile` uses
  Alpine's system OpenSSL instead - fine for experiments, not what users run.
- `go run ./tools/stealthfp verify -proxy http://127.0.0.1:8191 -reflector <reflector>`
  drives a search and an NZB-grab leg through the proxy to a fingerprint
  reflector (e.g. `https://tls.peet.ws`; confirm its JSON field paths) and diffs
  JA4 (full or resumed) / JA4H / Akamai and the User-Agent (product per leg,
  OS release line) against `golden.json`. peet.ws reports no JA4H; stealthfp
  computes it from the echoed headers. Exit 0 = still matches.
- Does the proxy resume TLS sessions like the real stack? `verify-live.sh`
  fails unless its second run offered `pre_shared_key` (the resumed JA4); on
  2026-12-09 it did. This needs a reflector that closes connections (peet.ws
  does) - the proxy pools one connection. A proxy that never resumes is a
  weaker tell than a wrong JA4, but note it.
- If a UA-only change was made and the runtime pins did not move, the handshake
  is unchanged - a verify pass confirms it; `golden.json` does not change.
- If OpenSSL/.NET moved, the JA4/Akamai are *expected* to change. The question
  is whether they now match a **real** Prowlarr/Radarr on the same runtime.
  Capture a real instance with `reference.sh` (step 1) and
  `stealthfp update-golden -search real-1.json,real-2.json -label "..."`; a
  leg without captures keeps its values, so say in the label where each leg
  came from. Recapture the search leg at least when the reference image moves
  its Alpine/OpenSSL line - that also refreshes `userAgentOS`. Golden is a
  recorded oracle of the *real stack*, never of the proxy - never update it
  from the proxy's own capture.
- Record which legs were verified live and which could not be (no reflector, no
  real instance) - say so rather than implying a check that didn't run.

## 4. Test

- `go test ./tools/stealthfp ./tools/chores` (native) - the verifier's
  compare/extract logic and the chores lookups.
- Full backend suite as the project documents it (vet, all tests incl. opt-in
  end-to-end ones, gofmt), covering `internal/stealthproxy`, `services/indexer`,
  `internal/nzbfetch` and the config tests. If a UA or pin changed, grep for any
  test asserting the old literal.
- Known flaky tests: rerun alone before treating them as failures, and say so.

## 5. Review

Part of every refresh. Hand the change to a fresh reviewer agent (strongest
available model) that hasn't seen your reasoning. Give it the diff, your step-1
table's *sources* (release pages, the reference stack's runtime), the
`stealthfp verify` output, and this task:

*"Review this refresh of mediastorm's usenet stealth proxy. (1) Confirm the
User-Agent defaults name real, currently-plausible Prowlarr/Radarr versions that
coexist in a real stack, that their OS is the one the reference image reports
(and ships the OpenSSL minor the proxy loads), and that all copies
(config/settings.go, Program.cs, admin_ui_settings_schema_sources.go) are identical. (2) If the OpenSSL/.NET pins changed, confirm the new
JA4/Akamai were verified against a REAL Prowlarr/Radarr on that runtime, not just
re-recorded from the proxy; check the OpenSSL release notes for ClientHello
changes. (3) Check any request-shape change matches what the real tool sends
(header order, query order), citing the observation. (4) Check no Prowlarr/Radarr
GPL source was copied. (5) Check the kill switch and fail-closed behaviour in
internal/stealthproxy are untouched. Report concrete evidence (file:line, release
URL, fingerprint)."*

Fix real findings with a test each and fold them into the matching commit; note
rejected findings with the reason.

## 6. Commit and report

One commit per theme (UA versions; runtime pins; request shape), per the
project's commit rules; don't push or deploy unless asked.

Tell the user, in their language:

- UA: old -> new Prowlarr/Radarr version strings and why;
- runtime: any OpenSSL/.NET change, and the before/after JA4/Akamai;
- what was verified live with `stealthfp` (and against a real instance) vs only
  reasoned from versions;
- whether `golden.json` was updated and from what reference;
- the review's findings and what was done with each;
- the commits; nothing pushed or deployed unless asked. If the user asks for a
  deploy, follow the project's deploy rules and afterwards check an opted-in
  indexer still returns results through the proxy.

Finally, update this chore's row in `CHORES.md` (repo root): *Last checked*,
*Result*, *State found*, and *Last full run* if this was a full run - in the
same commit as the work, or in a small commit of its own when the run changed
nothing else.
