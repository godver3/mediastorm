---
name: chore-audit
description: Check which of mediastorm's recurring maintenance chores are due - read CHORES.md, look for new upstream releases, run the cheap quick check of every chore that is due (Jellyfin Bridge compatibility, TRaSH/Sonarr/Radarr parity, default AI models, the vendored nntppool fork, dependencies, Docker/Windows image pins, the usenet stealth proxy fingerprint), record the results in CHORES.md, and report what needs a full run. Use this for periodic/scheduled maintenance checks, or whenever someone asks what maintenance is due, whether anything is outdated or overdue, or wants a health check of mediastorm's external dependencies - even if they don't say "audit" or "chores".
---

# Chore audit

`CHORES.md` (repo root) lists mediastorm's recurring maintenance chores
with an interval, extra triggers, and the last check. Each chore has a
`chore-*` skill in `.agents/skills/` with a **quick check** that is cheap
and changes no code. The audit runs those quick checks and tells the user
what needs a full run. It never does the full work itself - that needs the
user's go-ahead, takes hours, and each chore has its own review.

## 1. Read the index

- Read `CHORES.md`, `CONTRIBUTING.md`, and any `AGENTS.md` / `CLAUDE.md`
  in the repo and parent folders (often untracked).
- List every `chore-*` skill folder in `.agents/skills/`. A skill without a
  row, or a row without a skill, is a finding. A skill may own several rows
  (`chore-dependency-update`: Dependencies and Image pins); each row has its
  own quick check and result.

## 2. Check the setup

`.claude/skills` must be a working link to `.agents/skills` (listing it
shows the skill folders). If it is a small text file instead, Claude Code
sees no skills on this checkout - tell the user how to fix it
(`CONTRIBUTING.md`, "Maintenance chores"). Other agents read
`.agents/skills` directly and are unaffected.

## 3. Decide what to check

A chore's quick check runs when any of these holds:

- **interval passed:** today - *Last checked* ≥ its interval, or never
  checked;
- **not a real check:** *Last checked* is marked `(manual)`, or *Result*
  is `not run`;
- **something new upstream:** the cheap release lookups at the start of
  the quick checks show a version newer than *State found* - run these
  lookups for every chore on every audit, they take seconds:
  `go run ./tools/chores` (from `backend/`, no cgo needed) prints them all
  with the repository's side, `-json` for scripts; by hand:
  - Jellyfin server / web / Android TV stable tags (`git ls-remote`);
  - TRaSH-Guides `master` SHA, latest Sonarr and Radarr releases;
  - nntppool major lines (`go list -m -versions`);
  - the Dockerfile's and Windows package's pins (releases, base image
    digests, Debian/Node.js support ends) - the `image-pins` rows;
- **a trigger the user mentioned** (log lines, failing tests, a provider
  announcement).

Rows whose *Result* is already `update needed` or `decision needed` stay
open until a full run; report them even if not re-checked.

## 4. Run the quick checks

For every chore selected, read its skill and run only its **quick check**
(in `chore-arr-parity-refresh` that is step 1). Follow each skill's rules -
no downloads that need approval, no API keys unless the user provides
them. Where a quick check can't run here (no Docker, no network), record
`not run` with the reason instead of guessing.

Independent quick checks can run in parallel (separate agents, if
available), each returning: chore, result (`ok` / `update needed` /
`decision needed` / `not run`), state found, evidence (versions, URLs,
command output lines).

## 5. Record

Update each checked chore's row in `CHORES.md`: *Last checked* (today),
*Result*, *State found*. Leave *Last full run* and unchecked rows alone.
The audit commits `CHORES.md` once, on its own ("chore: audit maintenance
chores (<date>)"), following the project's commit rules; don't push
unless asked.

## 6. Report

Tell the user, in their language, short:

- a table: chore | why checked (or not) | result | key evidence;
- for each open `update needed` / `decision needed`: what triggered it,
  the rough size of the full run, and the skill that does it;
- anything `not run` and why; setup findings;
- when the next chore falls due.

Then ask which full chore runs to start - don't start them unasked.
