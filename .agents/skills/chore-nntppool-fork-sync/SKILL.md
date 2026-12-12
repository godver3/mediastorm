---
name: chore-nntppool-fork-sync
description: Keep mediastorm's patched copy of javi11/nntppool (backend/third_party/nntppool, wired in by a replace directive in backend/go.mod) in step with upstream - inventory mediastorm's patches, compare them with upstream's newer releases (including the newer major lines), port upstream fixes or plan a migration, draft upstream contributions so the fork can shrink, test, get it independently reviewed and report. Use this whenever nntppool/Usenet connection-pool behaviour is touched, upstream nntppool publishes a release, someone asks whether the vendored nntppool is outdated or can be dropped, PATCHED.md is edited, or a dependency update reaches github.com/javi11/nntppool - even if they don't say "fork".
---

# nntppool fork sync

mediastorm streams Usenet through `github.com/javi11/nntppool/v2`, but not
the published module: `backend/go.mod` has a `replace` to
`backend/third_party/nntppool`, a copy of v2.3.2 with mediastorm's own fixes
and features. `go.mod` still says v2.3.2, so dependency tools see nothing
to update, and upstream fixes never arrive on their own. The fork is
meant to be temporary: `third_party/nntppool/PATCHED.md` says to drop it
once upstream ships the fixes. This skill keeps that promise in view.

The flow is **inventory → upstream check → decide → implement → test →
review → report**. The independent review is part of every run, not
optional.

## Quick check

`go run ./tools/chores` (from `backend/`) lists every major line's newest
version in one pass. By hand: `chore-audit` runs this, and so should you
first. From `backend/`, list
the versions of each major line - `github.com/javi11/nntppool/v2`, `/v3`,
`/v4`, ... - with `go list -m -versions <module>`, continuing until a major
line has no versions. In a POSIX shell:

```
m=2; while out=$(go list -m -versions github.com/javi11/nntppool/v$m 2>/dev/null) && [ "$(echo $out | wc -w)" -gt 1 ]; do echo "$out"; m=$((m+1)); done
```

Compare the newest version with the state recorded in `CHORES.md`.
Nothing new and no open decision there → record `ok` and stop. Otherwise
record `update needed` / `decision needed` and do the full sync below (if
that is what you were asked to do).

## 0. Orient

- Project instructions: `CONTRIBUTING.md`, and any `AGENTS.md` /
  `CLAUDE.md` in the repo **and parent folders** (often untracked) -
  branch, commit and test rules there win.
- `backend/third_party/nntppool/PATCHED.md` - the documented patches.
- `git log -- backend/third_party/nntppool` (from the repo root) - every
  change since vendoring.
- The fork is **its own Go module** (`third_party/nntppool/go.mod`), so
  `go test ./...` in `backend` does not run its tests. It also needs cgo
  (`rapidyenc`), so build and test it in the project's documented Docker
  toolchain, not natively on hosts without a C compiler.
- Callers: `grep -rl 'javi11/nntppool' backend --include=*.go` outside
  `third_party` (importer, usenet streaming, config of providers and load
  modes).
- Licence: upstream is MIT; `third_party/nntppool/LICENSE` must stay.

## 1. Inventory mediastorm's patches

PATCHED.md can lag behind the code. Rebuild the list from the source of
truth:

From `backend/`:

```
go mod download github.com/javi11/nntppool/v2@v2.3.2
P="$(go env GOMODCACHE)/github.com/javi11/nntppool/v2@v2.3.2"
diff -ruNw --strip-trailing-cr -x '*_test.go' -x .github -x test.bin -x PATCHED.md "$P" third_party/nntppool
diff -rq --strip-trailing-cr "$P" third_party/nntppool   # added/removed files
```

`-w` hides gofmt realignment noise. Map every hunk to a PATCHED.md entry
and a commit. Hunks without an entry - including removed files and added
tests - are findings: document them in PATCHED.md.

## 2. Check upstream

- All major lines, until one returns nothing:
  `for m in v2 v3 v4 v5 v6 v7; do echo $m; go list -m -versions github.com/javi11/nntppool/$m; done`.
  Upstream moves fast and has rewritten the API more than once since v2
  (new client/provider types, different `Body` signature); compare against
  the **newest** major line, and read its migration notes (e.g. a
  `MIGRATION.md`) and changelog.
- Download the newest version the same way (`go mod download`, read it
  from the module cache). Don't build or run it outside tests.

For each mediastorm patch: does the newest upstream contain an equivalent
fix (same symptom gone, not necessarily same code)? Cite file:line.

For each upstream fix since v2.3.2: does the bug exist in mediastorm's copy
and matter for how mediastorm uses the pool?

## 3. Decide

Options, roughly in order of effort:

1. **Port upstream fixes** into the fork - small, keeps the fork. Each port
   becomes a PATCHED.md entry with the upstream commit it came from.
2. **Move to the newer upstream line** (e.g. v3), re-applying only the
   patches upstream still lacks - possibly a fork of the new line, possibly
   no fork. This changes the API for every caller; it is a project decision,
   so lay out the trade-off (callers to touch, patches left, risk) and ask
   the user before starting.
3. **Drop the fork** when upstream contains everything - remove the
   `replace`, the directory and PATCHED.md, update `go.mod`.

Independent of the choice: **draft upstream contributions** for patches
upstream still lacks (issue text or PR description with the RFC/bug
evidence and the test). Drafts only - posting is up to the user or the
maintainers. A patch upstream accepts is a patch the fork no longer
carries.

## 4. Implement

- Keep the fork's upstream structure; mediastorm-specific behaviour stays
  behind configuration (like `LoadMode`), defaults matching upstream where
  upstream's default is correct.
- One commit per ported fix or migration step, per the project's commit
  rules. Update PATCHED.md in the same commit as the code it describes.
- Protocol changes are checked against RFC 3977 (NNTP) and the yEnc
  conventions, not just against one server's behaviour.

## 5. Test

- Two runs, both in the Docker toolchain:
  - the fork as its own module - the documented Docker command with the
    work directory set to `third_party/nntppool`, `go vet ./... && go test
    -race ./...` (load mode, yEnc drain, error tests);
  - the full backend suite as the project instructions describe, including
    opt-in end-to-end tests - it covers the callers (importer, usenet
    streaming, pool health check).
- Upstream's own tests were dropped when vendoring. Copy the pristine
  `*_test.go` files into a scratch copy of the fork and run them there:
  failures point either at a mediastorm patch (expected - note it) or at a
  regression.
- Each PATCHED.md entry needs a test that fails without the patch; add one
  where missing.
- A real Usenet provider check only with the user's OK and credentials the
  user configures themselves; never type credentials. Report whether it
  ran.

## 6. Review

Part of every run. Hand the change to a fresh reviewer agent (strongest
available model) that hasn't seen your reasoning. Give it the diff, the
pristine upstream version(s) as paths, PATCHED.md, and this task:

*"Review this update of mediastorm's vendored nntppool. (1) Check every
mediastorm patch still fixes its documented bug, with a test that would fail
without it. (2) Check ported upstream fixes match upstream's intent and
don't undo a mediastorm patch. (3) Check NNTP protocol handling against RFC
3977 and yEnc framing, and connection reuse (a connection must never be
returned to the pool with unread data). (4) Look for races and deadlocks in
pool/provider selection. (5) Check PATCHED.md matches the actual diff
against upstream. Report concrete evidence (file:line, RFC section)."*

Fix real findings with a test each and fold them into the matching commit;
note rejected findings with the reason.

## 7. Report

Tell the user, in their language:

- upstream state (newest v2, newest major line, dates) and the fork's base;
- the patch inventory: still needed / fixed upstream / undocumented;
- what was ported, migrated or dropped, and what was left with reasons;
- upstream drafts written (paths), not posted;
- tests run (and whether a real provider was used), review findings and
  what was done with each.

Finally, update this chore's row in `CHORES.md` (repo root): *Last checked*,
*Result*, *State found*, and *Last full run* if this was a full run - in
the same commit as the work, or in a small commit of its own when the run
changed nothing else.
