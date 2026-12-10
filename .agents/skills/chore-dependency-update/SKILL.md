---
name: chore-dependency-update
description: Update mediastorm's dependencies safely - Go modules and toolchain (backend/go.mod), the web client's npm packages (web/), the Rust iroh host (backend/iroh-host), everything pinned in the Dockerfiles (base images, jellyfin-ffmpeg/BtbN ffmpeg, comskip, ccextractor/GPAC, OpenSSL, .NET SDK, yt-dlp, deno, pip packages) and the Windows package pins (backend/windows) - security fixes first, in reviewable batches, with changelog reading, full tests, an image build and smoke test, a mandatory independent review and a report. Use this whenever someone asks to update/bump/upgrade dependencies, govulncheck or npm audit reports vulnerabilities, a base image or ffmpeg needs a refresh, the Go version should move, a pinned tool is outdated, or a periodic dependency check is due - even if they only name one package.
---

# Dependency update

mediastorm pins a lot, deliberately: Go modules, an npm lockfile, Docker base
images by digest, versioned and mostly checksum-pinned downloads (ffmpeg
builds, comskip, ccextractor, yt-dlp, deno), and a separate lock for the
Windows package. Pinning makes builds reproducible, and it also means
nothing updates unless someone does it. Dependencies here tend to move only
when a feature needs them, so the gap grows quietly - including security
fixes in `golang.org/x/crypto` / `x/net` and OS packages in base images.

The flow is **inventory → prioritise → update in batches → test each batch
→ build and smoke-test the image → review → report**. The independent
review is part of every update, not optional.

## Quick check

This skill has two rows in `CHORES.md`: **Dependencies** (Go modules, npm,
Rust) and **Image pins** (everything `backend/Dockerfile` and the Windows
package pin). `chore-audit` runs both quick checks monthly, and so should
you first.

### Dependencies

- `govulncheck ./...` in the cgo toolchain container (see Orient; install
  it inside the container with `go install
  golang.org/x/vuln/cmd/govulncheck@latest`, not on the host) - it reports
  only vulnerabilities in code mediastorm actually calls;
- `npm audit` in `web/` (runs on the host; it reports all known advisories
  of installed packages, reachable or not - judge severity and whether the
  package ships to users or is dev-only);
- `cargo audit` in `backend/iroh-host` (in a `rust:` container, `cargo install
  cargo-audit --locked`). It reads RustSec only: also check the lockfile
  against OSV (`osv-scanner`, or the OSV API per crate), which carries
  GHSA-only advisories (e.g. block-buffer GHSA-qwgh-2vcv-g2f7 never
  appeared in cargo audit). Unmaintained-crate warnings are informational;
- the number of direct Go modules behind, with the full command from
  step 1 (`go list -m -u -f '...' all`), and *Last full run* in
  `CHORES.md`.

No govulncheck findings, no Rust advisories, no critical/high npm advisories in shipped code,
and the last full run is less than three months old → record `ok` and
stop. Otherwise record `update needed` and do the update below, security
items first (if that is what you were asked to do).

### Image pins

`go run ./tools/chores` (from `backend/`, no cgo) prints an `image-pins`
row per pin: jellyfin-ffmpeg, FFmpeg for comskip and the stealth proxy's
OpenSSL against the newest patch of **their own minor** (plus jellyfin-ffmpeg's
newest major as a note); ccextractor, GPAC, yt-dlp and deno against their
latest release;
the comskip commit; the BtbN build's age; the Go image against the newest
patch of its minor; each digest-pinned Docker Hub image against the digest
its tag points at today (a moved tag is a rebuilt base, usually OS security
updates); the Debian release and the Node.js line against endoflife.date;
the Dockerfile's pip pins against PyPI; the Windows Python and PostgreSQL
against their line; and whether `windows/dependencies.lock` pins the same
yt-dlp, deno, ccextractor, BtbN build and pip versions as the image. Not
covered: `tools/stealthproxy/Dockerfile`, the Postgres tag in
`docker-compose.yml`, the full `python-requirements.txt` closure.

- `decision needed` - a line is at or near its end of support (the Node.js
  row says "newer upstream", Debian's regular security support has ended),
  or a pin waits on a major move (a new jellyfin-ffmpeg major, a new Debian
  release) - lay out the impact, don't just bump;
- `update needed` - a security-relevant pin is behind and the last full
  run of this row is more than a month old: the Go image (stdlib fixes),
  OpenSSL, a base image digest, jellyfin-ffmpeg or comskip's FFmpeg patch
  level, the Windows PostgreSQL minor, or a tool with a published advisory
  for the pinned version (`gh api repos/<owner>/<repo>/security-advisories`
  for GPAC, yt-dlp, deno; `pip-audit` on `windows/python-requirements.txt`);
  or the Windows lock drifts from the image;
- otherwise `ok`.

When both apply, record `decision needed` and list the update items in
*State found* too.

Record the pins and what is behind in *State found* (versions, digest
dates), so the next run can tell new drift from old.

## 0. Orient

- Project instructions: `CONTRIBUTING.md`, `backend/Makefile`, and any
  `AGENTS.md` / `CLAUDE.md` in the repo **and parent folders** (often
  untracked) - branch/commit/PR rules win. When docs and the Dockerfile
  disagree, trust the Dockerfile.
- **Where things run.** The backend needs cgo (`rapidyenc`). Without a C
  compiler (e.g. plain Windows) `go build`, `go vet`, `go test` and
  `govulncheck` fail or type-check a stub. Run them in a container from the
  same `golang:` image the Dockerfile's builder uses, with ffmpeg installed
  for the end-to-end tests, e.g. from `backend/`:
  `docker run --rm -v "$PWD:/src" -w /src -e MEDIASTORM_FFMPEG_E2E=1 -e MEDIASTORM_JELLYFIN_WEB_E2E=1 <golang image> sh -c "apt-get update -qq && apt-get install -y -qq ffmpeg && go vet ./... && go test ./..."`
  (add Go module/build cache volumes to save time). `go list -m -u` works
  natively.
- Surfaces:
  - `backend/go.mod` / `go.sum` - `go` directive and modules. Leave
    `github.com/javi11/nntppool` to the `chore-nntppool-sync` skill: the
    dispatcher in `internal/usenetpool` depends on v5 details a plain bump
    does not check.
  - `web/package.json` / `package-lock.json`.
  - `backend/iroh-host/` (Rust, `Cargo.toml`/`Cargo.lock`). Leave
    `archive/` alone.
  - `backend/Dockerfile`: `FROM` lines (most pinned by digest, some by tag
    only, e.g. the .NET SDK; `rust:1-bookworm` floats the Rust minor
    version under a digest refresh), `ARG *_VERSION` / `*_SHA256` /
    `*_COMMIT` pins (OpenSSL and GPAC are pinned by version/tag without a
    checksum), `pip install` pins (only top-level packages are pinned).
    Comments next to pins explain constraints (why arm64 uses a different
    ffmpeg, the NVENC driver-floor and Dolby Vision checks, how release
    builds override yt-dlp) - read them before touching a pin.
  - `backend/tools/stealthproxy/Dockerfile` and its .NET project - a
    separate image with its own base images.
  - `backend/windows/dependencies.lock` (Python, Postgres, ffmpeg, yt-dlp,
    deno, ccextractor with SHA-256), `python-requirements.txt` (full
    closure), `frontend-ref.txt`. Tools that exist in both the Docker
    image and the Windows package move **together**.
  - `docker-compose.yml` - the Postgres image tag users run.

## 1. Inventory

- Go: `go list -m -u -f '{{if and (not .Indirect) .Update}}{{.Path}} {{.Version}} -> {{.Update.Version}}{{end}}' all`.
  Pseudo-version pins (`v2.1.2-0.2026...`) usually point at an
  unreleased fix - find out whether the tagged release contains it before
  moving. `govulncheck ./...` in the container (install with `go install
  golang.org/x/vuln/cmd/govulncheck@latest`) reports only vulnerabilities in
  code paths actually called - the priority signal. Newest Go release vs
  the `go` directive and the `golang:` image.
- web: `npm outdated`, `npm audit` (in `web/`).
- Rust: compare `Cargo.lock` against crates.io (`cargo update --dry-run`
  in a `rust:` container; `cargo outdated` only if installed).
- Docker: start from the `image-pins` rows of `go run ./tools/chores`
  (see Quick check). For each `FROM image:tag@sha256:...` the new digest is
  what `docker buildx imagetools inspect image:tag` reports (Docker Hub's
  tag digest is the same index digest); for each pinned download, the
  newest upstream release and its published checksum.
- Windows: the same tools in `backend/windows/dependencies.lock`, plus
  `python-requirements.txt` against PyPI and `pip-audit -r
  backend/windows/python-requirements.txt` (in a `python:3.12` container).
  To re-resolve the closure for Windows, use `uv pip compile
  --python-platform windows --python-version 3.12` (the
  `ghcr.io/astral-sh/uv` image): `pip --platform` refuses sdist-only
  packages such as `srt`. Try the bump against the existing pins first -
  often only the one line changes.

Write the inventory as a table (session scratchpad): item | current |
latest | kind (patch/minor/major) | security relevance | where pinned
(all places) | notes.

## 2. Prioritise and batch

1. **Security:** anything govulncheck/npm audit flags as reachable, then
   `golang.org/x/*` and crypto/TLS/auth libraries, then base image digests
   and OpenSSL.
2. **Patch/minor updates** in themed batches: Go `x/*`; other Go modules;
   web; Rust; Docker digests; media tools (ffmpeg, comskip, ccextractor,
   GPAC); download tools (yt-dlp, deno); Windows package; Python packages.
3. **Major versions and platform moves** (a new Go minor is routine; a new
   major module path, npm majors, Debian `bookworm` → next release, ffmpeg
   major, Node major, Postgres major): one per batch, each only after
   reading its migration notes. Platform moves and anything users must act
   on (Postgres major, a raised GPU driver floor) are project decisions:
   lay out the impact and ask the user first.

Skip what doesn't pay: a major with large breaking changes and no security
or feature need can wait - list it with the reason.

A security batch holds only items with an advisory that reaches
mediastorm. A big jump whose fixes mediastorm can't reach is maintenance,
not security, even if the old version has CVEs: GPAC 2.4 -> 26 fixed NHML
demuxer bugs, but ccextractor uses libgpac only for MP4 input, and
ccextractor's own CI still builds against GPAC 2.4. Such a jump needs a
real functional test (an actual caption extraction), not just `-V`.

Routine-update branches that touch the same files as an open security PR
(go.mod, the Dockerfile) can stack on it; say so in the PR text.

## 3. Update a batch

- Read the changelog/release notes between current and target for every
  item in the batch. Note breaking and behaviour changes that hit
  mediastorm's usage (grep the callers).
- Go: `go get <module>@<version>` per module, then `go mod tidy` with the
  **same Go version as the builder image**. If a module requires a newer
  `go` directive, move the directive, the Dockerfile's `golang:` image
  (it builds with `GOTOOLCHAIN=local`) and the test container together -
  otherwise the image build breaks.
- web: `npm install <pkg>@<version>` (updates the lockfile), then the web
  checks from CONTRIBUTING (`typecheck`, `lint`, `test`, `build`).
- Docker digests: replace the digest with the one of the *same tag*
  resolved now; changing the tag is a separate, deliberate step. Tag-only
  `FROM` lines: pinning them to a digest is an improvement worth proposing.
- Versioned downloads: download the new artefact, compute its SHA-256 and
  compare against the checksum the project itself publishes (release page,
  `.sha256` file, signed checksums). Never take a checksum only from a
  mirror or third-party page, never "fix" a mismatch by updating the pin
  without finding out why. Where a pin has no checksum (OpenSSL, GPAC),
  verify the upstream signature/checksum while updating and propose adding
  the checksum. Where each project publishes it: OpenSSL a `.tar.gz.sha256`
  on its GitHub release; FFmpeg a `.tar.xz.asc` signature, checked against
  https://ffmpeg.org/ffmpeg-devel.asc (fingerprint FCF9 86EA 15E6 E293
  A564 4F10 B432 2F04 D676 58D8); yt-dlp `SHA2-256SUMS`; deno a
  `.zip.sha256sum` per asset; BtbN `checksums.sha256` in the release;
  EnterpriseDB's PostgreSQL zips have none - download and hash them
  yourself and say so in the PR.
- A finding that newer versions "fix" by removing the package is not fixed
  by bumping: `golang.org/x/crypto/openpgp` (GO-2026-5932) moved into a
  separate, still vulnerable module. Migrate to a maintained replacement
  (`github.com/ProtonMail/go-crypto/openpgp`) and check its verification
  is no weaker (signature types, key flags, expiry handling with a `nil`
  config), with an end-to-end test against a real signature.
- New releases can pick up optional libraries they find in the builder:
  GPAC 26 links libcurl if present (the runtime image has none, so
  ccextractor failed to start) - disable what isn't needed
  (`./configure --use-curl=no`) and check `ldd` in the smoke test.
- npm majors: eslint-plugin-react-hooks 7's recommended set adds the React
  Compiler rules, which flag existing code - keep the classic two rules
  and leave adopting the rest to a separate change. typescript-eslint's
  peer range caps the TypeScript major (check `npm view typescript-eslint
  peerDependencies`).
- Keep the guard rails: build-time checks in the Dockerfile (driver floor,
  feature checks, `--version`/`-V` assertions) must still pass. If a new
  ffmpeg raises the NVIDIA driver floor, that is a user-facing change -
  say so.
- `tools/stealthproxy`: the proxy's **OpenSSL and .NET base set its
    TLS/JA4 and HTTP/2 fingerprint** - do **not** bump them here. They are
    owned by `chore-stealth-proxy-refresh`, which moves them to match a real
    Prowlarr/Radarr stack and then re-verifies the fingerprint with
    `tools/stealthfp`. If a security fix needs one to move, note it and hand it
    to that chore rather than bumping it on a currency schedule. (A security
    release of the same OpenSSL minor the reference stack already runs may
    go into a security batch, verified as in step 5.) Any other,
    non-fingerprint pin in `tools/stealthproxy` updates like any other, with its
    own tests.
- One commit per batch, per the project's commit rules.

## 4. Test each batch

- Full backend suite in the container (see Orient): `go vet ./...`,
  `go test ./...` with the opt-in end-to-end tests enabled, gofmt.
  `third_party/*` forks are separate modules - run their tests too if the
  batch touched anything they import. Long runs in the background.
- Areas with outsized risk - run their tests and read their diffs
  carefully: database driver and migrations (`pgx`, `goose`), auth
  (`go-pkgz/auth`, `x/crypto`), OpenAPI contract tests (`kin-openapi`),
  release parsing (`regexp2`, `ptt-go` - run the arr parity tests), usenet
  decode (`rapidyenc`, `nzbparser`, `rardecode`), ffmpeg/HLS (e2e tests).
- Known flaky tests: rerun alone before treating them as failures, and
  say so. Don't run vitest while an image build or a Go suite runs: its
  `findBy...` queries time out under load and look like failures.

## 5. Build and smoke-test the image

After the Docker batches (and once at the end), build from the repo root:
`docker build -f backend/Dockerfile .`. A cold build compiles Rust (iroh,
ccextractor), GPAC, OpenSSL and a static ffmpeg for comskip - expect
15-30 minutes; run it in the background. arm64 under QEMU (buildx with
binfmt) can take an hour or more - do it when arch-specific pins changed,
otherwise say it wasn't built. The builder stage runs no tests; the
container tests above are the test gate.

Smoke test on throwaway containers, never real data:
- a throwaway `postgres` container matching `docker-compose.yml`, and the
  image pointed at it via `DATABASE_URL` - without it, migrations and the
  datastore never run, so `pgx`/`goose` bumps go unchecked;
- `GET /health` (only proves the server listens) and `GET /api/version`;
  the startup log shows migrations applied cleanly;
- bundled tools report their pinned versions: `ffmpeg -version`,
  `ffprobe -version`, `yt-dlp --version`, `deno --version`,
  `ccextractor -V`, comskip, the Python venv (`parsett`, `subliminal`
  import), and the iroh and stealthproxy binaries start;
- `ldd` on the self-built binaries (`ccextractor`, `comskip`) shows no
  `not found`;
- after an OpenSSL or .NET change in the stealth proxy: run the proxy
  straight from the built image (`docker run --entrypoint
  /opt/stealthproxy/fpproxy -e LD_LIBRARY_PATH=/opt/stealthproxy/openssl35
  -e FP_LISTEN=http://+:8191/ -e FP_ALLOWED_HOSTS=tls.peet.ws ...`; from
  Git Bash prefix `MSYS_NO_PATHCONV=1`) and compare with
  `go run ./tools/stealthfp` (see `chore-stealth-proxy-refresh`).

Remove the containers afterwards.

## 6. Review

Part of every update. Hand the change to a fresh reviewer agent (strongest
available model) that hasn't seen your reasoning. Give it the diff, the
inventory's *sources* (changelog/release URLs), and this task:

*"Review this dependency update of mediastorm. (1) For each bumped item,
read its changelog between old and new and find breaking or behaviour
changes that affect how mediastorm uses it; cite the caller file:line.
(2) Verify every changed checksum and digest is the official artefact
(source of the published checksum, same tag for digests), and that tools
pinned in several places (Dockerfile, backend/windows) moved together.
(3) Look for supply-chain risk: new transitive dependencies,
renamed/transferred packages, licence changes (copyleft entering), install
scripts. (4) Check the Go directive, builder image and test container
agree, and the Dockerfile guard rails still enforce what their comments
promise. (5) Check skipped updates and their reasons. Report concrete
evidence."*

Fix real findings with a test each and fold them into the matching batch
commit; note rejected findings with the reason. Have the reviewer check
the commit messages too: CVE counts and severities belong from the
vendor's own security page, and "fixed only in X" from the advisory's
affected ranges (vitest's advisories were fixed in 4.1.12, not only 5.x).

## 7. Report

Tell the user, in their language:

- the inventory summary: updated / skipped (with reasons) / needs a
  decision (majors, platform moves, user-facing changes);
- vulnerabilities before → after (govulncheck, npm audit);
- per batch: what changed, notable changelog items, test results;
- image build and smoke-test result, architectures built;
- the review's findings and what was done with each;
- stale project docs noticed on the way (as suggestions);
- the commits; nothing pushed or released unless asked. If the project
  sends dependency updates upstream as PRs, the batches are the PR units.

Finally, update this chore's rows in `CHORES.md` (repo root) - Dependencies
for Go/npm/Rust, Image pins for the Dockerfile and Windows pins, each only
for what this run covered: *Last checked*, *Result*, *State found*, and
*Last full run* if this was a full run of that part - in the same commit as
the work, or in a small commit of its own when the run changed nothing
else.
