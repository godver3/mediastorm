---
name: chore-nntppool-sync
description: Keep mediastorm's Usenet connection pool in step with javi11/nntppool - check for new v5 releases and newer major lines, verify the v5 behaviour that mediastorm's dispatcher in backend/internal/usenetpool relies on (error types and texts, Factory and login deadlines, drain on cancel, 502 removal and reconnect, CRC reporting, yEnc header offsets), bump the module, run the pool's end-to-end tests under the race detector, get the change independently reviewed and report. Use this whenever an nntppool release appears, a dependency update reaches github.com/javi11/nntppool, internal/usenetpool or Usenet failover/streaming behaviour is touched, or someone asks whether nntppool is outdated - even if they only say "usenet pool" or "connection pool".
---

# nntppool sync

mediastorm streams Usenet through `github.com/javi11/nntppool/v5`, with no
fork: `backend/internal/usenetpool` runs **one v5 client per provider** and
keeps mediastorm's own dispatcher in front of them (fill/balanced load
modes, a slot per configured connection, waiting on any provider, misses
vs failures, backups last, providers out of rotation). The package doc in
`pool.go` and the commit that introduced it explain why.

Because each v5 client has a single provider, v5's own provider failover
never runs, and the dispatcher leans on details of v5's behaviour that
are not part of any API promise. A v5 release can change them without a
compile error. That list (below) is what this chore protects.

The flow is **quick check → read the release → check the assumptions →
bump → test → review → report**. The independent review is part of every
full run.

## Quick check

From `backend/`: `go run ./tools/chores` prints the newest release of the
major line in `go.mod` and any newer major line. By hand:
`go list -m -versions github.com/javi11/nntppool/v5`, then `/v6`, `/v7`,
... until a line has no versions.

Nothing newer than `go.mod` and no open decision in `CHORES.md` → record
`ok` and stop. A newer v5 → `update needed`. A newer major line →
`decision needed` (a migration; lay out the trade-off and ask before
starting).

## 0. Orient

- Project instructions: `CONTRIBUTING.md`, and any `AGENTS.md` /
  `CLAUDE.md` in the repo **and parent folders** (often untracked) -
  branch, commit and test rules there win.
- `backend/internal/usenetpool/`: `pool.go` (provider setup, dialer,
  `body`, `fetchFrom`), `dispatch.go` (slots, order, out-of-rotation),
  `reader.go` (`BodyReader`, yEnc headers), `metrics.go`, and the tests -
  `pool_test.go` uses fake clients, `integration_test.go` runs the real v5
  client against an in-process NNTP server.
- Callers: `grep -rln 'usenetpool' backend --include=*.go` (importer,
  usenet streaming, health checks, pool manager).
- v5 needs cgo (`rapidyenc`): build and test in the project's documented
  Docker toolchain, not natively on hosts without a C compiler.

## 1. Read the release

Download the old and the new version into the module cache
(`go mod download github.com/javi11/nntppool/v5@<version>`) and diff them
(`diff -ruN -x '*_test.go' "$(go env GOMODCACHE)/github.com/javi11/nntppool/v5@<old>" ...@<new>`).
Read the changelog and release notes too, but the diff is the source of
truth. Note every change to the files and symbols the list below names.

## 2. Check the assumptions

For each point, find the v5 code it depends on in the **new** version and
cite file:line. If it changed, adapt the dispatcher (and its test) in the
same commit as the bump.

1. **Fetch contract.** `Client.Fetch(ctx, Req{MessageID, Writer, OnMeta})`
   streams decoded bytes into `Writer` and calls `OnMeta` with the yEnc
   headers before the first byte. 430/423 map to `ErrArticleNotFound`. A
   bad CRC returns the body together with `ErrCRCMismatch`; an
   `ExpectedCRC` of 0 means "no CRC given", not a mismatch.
2. **yEnc offsets.** `YEncMeta.PartBegin` is 0-based (`reader.go`
   `yencHeaders` relies on it).
3. **Errors the dispatcher matches** (`providerUnusable`,
   `connectionDied` in `dispatch.go` / `pool.go`): `ErrMaxConnections`
   (502/400), `ErrConnectionDied`, and the **texts** `"nntp auth:"`,
   `"nntp greeting:"` and `"no main providers"` (v5 dropped the provider
   after a 502). Texts break silently: grep for them in v5. Also check
   that terminal errors still wrap their cause with `%w`.
4. **Connection factory.** `Provider.Factory` overrides Host/TLS. v5 reads
   the greeting, AUTHINFO and the DATE ping without a deadline and clears
   deadlines with a zero time; `loginConn` keeps a deadline until v5 sets
   its first non-zero one, and treats that first deadline as "logged in"
   (and a 4xx/5xx reply or failed read before it as a failed login) for
   the provider's `loginGuard`. If v5 now bounds the login itself or
   changes when it sets its first deadline, both the wrapper and the
   guard's success signal need another look.
5. **Abort and drain.** Cancelling a request mid-body makes v5 drain up to
   `AbortDrainBytes` (default 1 MiB) and close the connection beyond that;
   `drainTime` holds the slot for about as long.
6. **Removal after 502 and `ReconnectDelay`.** v5 removes a provider after
   a 502 and re-adds it after `ReconnectDelay` (set to 5 s).
7. **Timeouts and retries.** `AttemptTimeout` (adaptive) and v5's own
   retry of a dead pooled connection (`maxConnDiedRetries`); the
   dispatcher adds one retry of its own and a 2.5 s first-byte failover.
   That timeout also runs while v5 dials: `mustDial` guesses from
   `Client.Stats().Providers[].ActiveConnections` whether v5 has to dial
   first, and a first-byte timeout then fails over without counting
   against the provider. Check that `Stats` still counts open (idle and
   busy) connections that way.
8. **Warm connections.** `MinConnections` keeps `warmConnections` (2)
   per provider open, as the v2 pool did. v5 redials a failed warm slot
   about a second later, also with a wrong password; the dialer's
   `loginGuard` makes it back off (5 s doubling to 5 min) instead.
   Re-check v5's warm-slot redial: if v5 gains its own backoff, the guard
   can go.

Also look for new v5 features that would let the dispatcher shrink (load
modes, per-provider queue waiting, a runtime strategy switch, a login
timeout). Draft an upstream issue or PR text for what mediastorm still
adds on top - drafts only, posting is up to the user.

## 3. Bump

Update `go.mod`/`go.sum` (`go get github.com/javi11/nntppool/v5@<new>`,
`go mod tidy`). One commit for the bump and the adaptations it needs, per
the project's commit rules.

## 4. Test

All in the Docker toolchain:

- `go vet ./... && go test -race ./internal/usenetpool/` - the end-to-end
  tests cover DATE 111, AUTHINFO, yEnc headers, failover, connection
  limits, dropped and abandoned connections, drain, 502, silent servers,
  slow dials, warm connections, login backoff, dead accounts and CRC
  mismatches.
- Timing-sensitive tests a second time under load:
  `go test -race -count=200 -run 'TestV5' ./internal/usenetpool/`. A test
  that fails a few times in 200 is a finding, not noise.
- The full backend suite as the project instructions describe, including
  opt-in end-to-end tests.
- A real Usenet provider check only with the user's OK and credentials the
  user configures themselves; never type credentials. Report whether it
  ran.

## 5. Review

Part of every full run. Hand the change to a fresh reviewer agent
(strongest available model) that has not seen your reasoning. Give it the
diff, the old and new v5 source as paths, and this task:

*"Review this nntppool v5 update in mediastorm. (1) For each assumption
listed in .agents/skills/chore-nntppool-sync/SKILL.md section 2, check
against the new v5 source whether it still holds, with file:line. (2)
Check connection reuse: a connection must never go back to the pool with
unread data. (3) Look for races and deadlocks in the dispatcher's slot and
rotation handling. (4) Check that failover never duplicates bytes already
written to the caller. Report concrete evidence."*

Fix real findings with a test each and fold them into the bump commit;
note rejected findings with the reason.

## 6. Report

Tell the user, in their language:

- the version in `go.mod`, the newest v5 and any newer major line (with
  dates);
- for each assumption: holds / changed and adapted;
- what was bumped or left, with reasons; upstream drafts written (paths),
  not posted;
- tests run (and whether a real provider was used), review findings and
  what was done with each.

Finally, update this chore's row in `CHORES.md` (repo root): *Last
checked*, *Result*, *State found*, and *Last full run* if this was a full
run - in the same commit as the work, or in a small commit of its own when
the run changed nothing else.
