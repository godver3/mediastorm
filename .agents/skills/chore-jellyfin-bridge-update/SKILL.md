---
name: chore-jellyfin-bridge-update
description: Bring mediastorm's Jellyfin Bridge (backend/internal/jellyfinbridge, backend/internal/jellyfinweb) up to a newer Jellyfin release - find the API changes between the versions the bridge targets and the new server/client releases, implement what the official clients need, test, verify against real clients as far as possible, and get the change reviewed. Use this whenever a new Jellyfin server version (10.x, 12.x, ...) or a new jellyfin-web / Jellyfin Android TV release is out, when the bridge's reported ServerVersion or jellyfinweb.SupportedMajor should be raised, when a Jellyfin client says the server is too old, unsupported or "not recommended", when bridge logs show "[jellyfin-bridge] unhandled" requests from a newer client, or when someone asks whether the bridge is still compatible with current Jellyfin apps - even if they don't say "update".
---

# Jellyfin Bridge update

The bridge pretends to be a Jellyfin server. Clients see two things: the
version string it reports and the API surface it answers. Both drift as
Jellyfin moves on, roughly once a year per server release, and the official
clients raise their minimum server version one or two releases later. This
skill walks a release gap end to end: **find → decide → implement → test →
verify → review → report**. The independent review (step 6) is part of
every update, not an optional extra.

What to keep in mind throughout:

- **Android TV branches on the reported version; jellyfin-web mostly
  doesn't.** Android TV switches code paths on the server version (device
  profile features, warnings, refusal below its minimum), so raising
  `ServerVersion` turns those paths on at once. jellyfin-web only has the
  SDK's minimum-version check; what changes for it is simply which calls the
  new release makes. So: for Android TV, hunt version gates; for web, diff
  the calls. Raise `ServerVersion` last, after everything it unlocks works.
- **Most server changes don't matter.** Admin, plugins, scheduled tasks,
  library scanning, user management and server-side transcoding internals
  are never called by the clients the bridge targets. What matters is the
  intersection: changed server API × actually called by a client.
- **Time-box the exploration.** The raw diffs between majors are huge
  (hundreds of web files). Filter as described below and work from client
  calls inward; don't read the server diff end to end.

## Quick check

Cheap, no clones needed; `chore-audit` runs this, and so should you first.
`go run ./tools/chores` (from `backend/`) shows the versions below in one
pass; the commands are the manual way.

- Newest stable tags of `jellyfin/jellyfin`, `jellyfin/jellyfin-web` and
  `jellyfin/jellyfin-androidtv`, e.g.
  `git ls-remote --tags --refs https://github.com/jellyfin/jellyfin | sed 's#.*refs/tags/##' | grep -vE -- '-(rc|beta|alpha)' | sort -V | tail -1`;
  also note any newer Android TV pre-release.
- Compare with `ServerVersion` in
  `backend/internal/jellyfinbridge/server.go`, `SupportedMajor` in
  `backend/internal/jellyfinweb/updater.go`, and the state recorded in
  `CHORES.md`.

The bridge targets the newest releases and nothing is new since the last
row → record `ok` in `CHORES.md` and stop. Otherwise record `update
needed` and do the full update below (if that is what you were asked to
do).

## 0. Orient

Project instructions first: `CONTRIBUTING.md`, and any `AGENTS.md` /
`CLAUDE.md` in the repo **and in parent folders** (often untracked; a
workspace around the repo may hold the real branch, test, commit and
deploy rules). Those rules win over
anything generic here.

Then the bridge - these hold the conventions your change has to fit:

- `backend/internal/jellyfinbridge/server.go` - `ServerVersion` and the
  comment naming each client's minimum version; `notFound` logs
  `[jellyfin-bridge] unhandled <METHOD> "<path>"` for every route the bridge
  lacks.
- `backend/internal/jellyfinbridge/routes.go` - the whole API surface. Paths
  are registered lowercase (`lowercasePath` in server.go); many exist in a
  modern and a legacy `/Users/{uid}/...` form, both registered.
- `backend/internal/jellyfinbridge/dto/dto.go` - response types.
- `socket.go`, `syncplay.go` - the WebSocket (session messages,
  keep-alive) and SyncPlay. Clients depend on these too; message types and
  payloads change between releases like REST does.
- `clientcaps.go` - parses the client's DeviceProfile; Jellyfin's
  `MediaBrowser.Model/Dlna` types change between releases.
- `backend/internal/jellyfinweb/updater.go` - `SupportedMajor`, the
  jellyfin-web major release the bridge downloads (signed official build)
  and serves at `/web`.
- `bridge_test.go` - `newHarness`, `h.do`, `h.login`; `h.doWithClient` in
  `playback_test.go`. Client-specific tests (`androidtv_test.go`,
  `plezy_test.go`, `webclient_test.go`, ...) show how a real client's
  request sequence is replayed.
- `guides/jellyfin-bridge.md` - user docs; may name supported versions.

## 1. Pin the ranges and get the sources

**The bridge has two "from" versions, and they can differ:**

- web client range: from `SupportedMajor` (the web major the bridge already
  serves) to the newest stable jellyfin-web release;
- server/Android TV range: from `ServerVersion` (what clients are told) to
  the newest stable server release, and Android TV from the release whose
  minimum/recommended version matched `ServerVersion` to its newest stable
  release.

If they already differ (e.g. web 12.x served while `ServerVersion` says
10.11.x), say so in the report: the web client then already runs against
the bridge with a server version it considers old.

**Reference clones:** `jellyfin/jellyfin`, `jellyfin/jellyfin-web`,
`jellyfin/jellyfin-androidtv`. Look next to the repo checkout first (a
sibling like `../jellyfin`, or one level further up from a worktree);
otherwise make full (not shallow) clones in a scratch/cache directory.
`git fetch --tags` is fine; never checkout, pull, `npm install` or build in
shared clones - other work may rely on their state. Read files at a release
with `git show <tag>:<path>` and compare with `git diff <tagA> <tagB> --`.

**Picking tags:** the newest *stable* tag, not an `-rc`/`-beta`.
`git tag --sort=-v:refname` ranks `v12.0-rc7` above `v12.0`, so filter:
`git tag --sort=-v:refname | grep -vE -- '-(rc|beta|alpha)' | head -1`.
Note the next pre-release too (e.g. an Android TV beta) as "coming next".
Jellyfin jumped from `10.11.x` to `12.0` (no 11), so don't assume `10.`.

**History caveat:** release lines are branches - `v10.11.11` is not an
ancestor of `v12.0`. `git diff A B` (tree compare) is right; `git log A..B`
lists thousands of commits including backports. For commit evidence use
`git log --cherry-pick --right-only --no-merges A...B -- <paths>`.

**SDK versions:** never read them from `node_modules` - that is whatever
the clone's working tree installed, not the release. Use
`git show <tag>:package.json` (`@jellyfin/sdk`) and
`git show <tag>:gradle/libs.versions.toml` (`jellyfin-sdk`). The Kotlin
SDK's `Jellyfin.minimumVersion` / `Jellyfin.apiVersion` live in
`jellyfin/jellyfin-sdk-kotlin` (not cloned): read them from that repo at
the matching tag (GitHub raw file or a clone), file
`jellyfin-core/src/commonMain/kotlin/org/jellyfin/sdk/Jellyfin.kt` or
wherever a search for `minimumVersion` leads.

## 2. Find the changes that matter

Work from the clients inward - it keeps the list short.

**a. Android TV version gates.** In the current tree:
`ServerRepository.kt` (`minimumServerVersion`, `recommendedServerVersion` =
SDK `apiVersion` - below it the app shows a "not recommended" warning,
`upcomingMinimumServerVersion`), `Server.kt` (`versionSupported`). Gates
come and go between releases (e.g. "only use 10.11 video range types on
10.11 servers" in the device profile), so search the history, not just the
tree:
`git log --cherry-pick --right-only -p -G'ServerVersion\(|serverVersion' A...B -- app/src/main`.
For each gate: what it switches on, and whether the bridge answers it.

**b. jellyfin-web.** The only server-version check is the SDK minimum
(`compareVersions(self.minServerVersion(), result.Version)` in
`src/lib/jellyfin-apiclient/connectionManager.js`, fed by the SDK's
`MINIMUM_VERSION`). Everything else is the call diff:
`git diff <old> <new> -- src ':!src/strings' ':!src/apps/dashboard' ':!**/*.test.*'`
filtered for `get\w+Api(`, `apiClient.`, `ApiClient.`, `getUrl(`, `ajax(`,
new query parameters on existing calls, and new response fields read. An
SDK bump in `package.json` can change request shapes with no `src` diff -
diff the SDK's generated client between the two SDK versions if it moved.

**c. Android TV calls.** `git diff <old> <new> -- app/src/main ':!**/res/values-*'`
(Kotlin and Java) filtered for `api.\w+Api.`, `\.\w+Api\.`, `Api\.get\w+Url(`
(stream/image URLs are built, not called), `subscribe`/WebSocket message
types, and DTO fields read from responses.

**d. Server changes, to understand (a)-(c).** `git diff --stat` between the
server tags on `Jellyfin.Api/Controllers`, `Jellyfin.Api/Models`,
`Jellyfin.Api/Auth`, `MediaBrowser.Model/Dto`, `MediaBrowser.Model/Entities`,
`MediaBrowser.Model/Session`, `MediaBrowser.Model/LiveTv`,
`MediaBrowser.Model/Querying`, `MediaBrowser.Model/Dlna`,
`MediaBrowser.Model/MediaInfo`, `MediaBrowser.Model/Configuration`,
`Jellyfin.Data/Enums`, `src/Jellyfin.LiveTv`, and the WebSocket listeners.
Look for renamed/removed routes, new required parameters, changed
defaults, new enum values, fields that became non-nullable, changed auth
(header format, QuickConnect). Not a to-do list of its own.

**e. Map each relevant change onto the bridge** (`routes.go`, `dto.go`,
`socket.go`, `clientcaps.go`) and classify it:

| Class | Meaning | Action |
|---|---|---|
| breaks | A client errors, loops, hides content, warns or refuses the server | must fix |
| degrades | Feature missing or wrong but the client still works | fix if cheap, else list |
| new feature | Optional new capability | list for the user, don't build unasked |
| irrelevant | Admin/server-only, or no targeted client calls it | list briefly |

Write the table down (session scratchpad, not the repo) with the client
file:line or server commit proving each row. If a row needs a product
decision (user-visible new behaviour), ask the user; otherwise continue.

## 3. Implement

- Follow the project's branch rules. One theme per commit: compatibility
  fixes first, the version bump as its own commit at the end.
- Match the real client's request exactly - copy path, query parameters,
  body and auth header from the client source into the test rather than
  writing what you think the client sends.
- Answer new fields with what the bridge actually knows; omit rather than
  invent. When Jellyfin made a field non-nullable that clients now
  dereference, always send it.
- New routes: lowercase, auth wrapper like their neighbours, legacy
  `/Users/{uid}/...` form too if Jellyfin still has one.
- **Bump last:**
  - `ServerVersion` and its comment listing client minimums. Aim for at
    least Android TV's `recommendedServerVersion`, and only as high as the
    bridge really handles.
  - `SupportedMajor` if jellyfin-web changed major. The admin setting's
    description reads it, nothing to edit there.
  - Tests: bridge_test.go asserts `ServerVersion` via the constant. The
    `Version="10.11.0"` strings in auth headers are *client* versions, so
    leave them unless a test is about a specific client release.
  - `guides/jellyfin-bridge.md` if it names versions.
- Check code that parses or compares versions (client `Version=` from the
  auth header, `SupportedMajor` matching, anything splitting on `.`) still
  works for a two-part `12.0` and for majors above 10.

## 4. Test

- One test per fixed row, in the harness style, named after the behaviour
  (`TestAndroidTV12LoadsHomeRows`, not `TestFix1`), with the real client's
  `Client=`/`Version=` auth header.
- A gate test: with the new `ServerVersion`, replay the requests each
  Android TV gate issues and assert none hits `notFound`.
- Run the full backend suite as the project instructions describe -
  `go vet ./... && go test ./...` including opt-in end-to-end tests (e.g.
  FFmpeg ones) - plus gofmt. If the backend can't build on the host (cgo),
  use the documented Docker command. Long runs in the background.
- Known flaky tests: rerun them alone before treating them as failures, and
  say so in the report.

## 5. Verify against real clients

Tests prove the requests you thought of; real clients find the rest. Do
what's possible within about an hour, and say precisely what wasn't done.

- **Route coverage check (always):** list every endpoint the new clients
  can call (step 2b/2c, or the SDK's generated client at the version the
  release pins) and check each against `routes.go`. Each unmatched one is
  either "irrelevant" in the table or a bug.
- **jellyfin-web, if a bridge instance you may use exists** (a local dev
  stack, or a test environment the user names - never production unless
  the user asks in this turn): the bridge's own `/web`, which serves the
  signed official build of `SupportedMajor`, is the realistic way; avoid
  running the web dev server from the reference clone (needs a checkout and
  `npm ci` of third-party code). Click through sign-in, home, a movie, a
  series, Live TV, playback start/stop; watch console and network for
  4xx/5xx and the bridge log for `unhandled`. Don't type real passwords or
  tokens into pages; ask the user to sign in, or use a test account on a
  local instance. If no instance is available, don't build one from
  scratch - say "not run against a live client".
- **Android TV / other apps:** usually not runnable here. Replay their
  startup and playback sequences in harness tests and list them as
  "replayed, not run on a device".
- **After a deploy** (only when the user asks for one, under the project's
  deploy rules): grep the bridge log for `[jellyfin-bridge] unhandled` and
  client errors after real use.

## 6. Review

Part of every update, not optional - including small ones. You wrote the
change against the requests you found; a reviewer that didn't see your
search finds the ones you missed. Hand the change to a fresh reviewer agent
(strongest available model) that has not seen your reasoning. Give it the
diff, the paths of the reference clones with the compared tags, and this
task:

*"Review this update of mediastorm's Jellyfin Bridge from <old> to <new>.
(1) Find requests the new jellyfin-web, Android TV and Jellyfin server
releases make or expect that the bridge answers wrongly or not at all,
including WebSocket messages. (2) Check every Android TV version gate
between <old> and <new> against what the bridge now reports. (3) Check
response fields clients dereference are always sent. (4) Check the tests
replay the clients' real requests (paths, parameters, auth header) rather
than idealised ones. (5) Check that no Jellyfin source code (GPL-2.0) was
copied or closely paraphrased into the bridge - it is a reimplementation of
the observable API. Report concrete evidence (client or server file:line,
bridge file:line)."*

Don't give it your table or your assessment - an independent read is the
point. Fix real findings with a test each and fold them into the matching
commit; note rejected findings with the reason. If the fixes were
substantial, run the review once more on the result.

## 7. Report

Tell the user, in their language:

- from → to for each range (web, server/Android TV, SDKs), with release
  dates, and any split between `SupportedMajor` and `ServerVersion`;
- the table from step 2e, short: fixed / listed / skipped;
- tests added and the full-suite result (name any flaky reruns);
- what was verified with real clients and what was only replayed;
- the review's findings and what was done with each;
- the commits, and that nothing is pushed or deployed unless asked;
- what's coming next (pre-release tags, a raised
  `upcomingMinimumServerVersion`) as the hint for the next run.

Finally, update this chore's row in `CHORES.md` (repo root): *Last checked*,
*Result*, *State found*, and *Last full run* if this was a full run - in
the same commit as the work, or in a small commit of its own when the run
changed nothing else.
