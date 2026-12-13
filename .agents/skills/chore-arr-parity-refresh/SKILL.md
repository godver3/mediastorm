---
name: chore-arr-parity-refresh
description: Keep mediastorm's Sonarr/Radarr-compatible release evaluation (backend/internal/arr, internal/trash, tools/arrparity) in step with TRaSH-Guides and current Sonarr/Radarr releases - check live TRaSH against the engine, refresh the bundled TRaSH snapshot, recapture the parity fixtures against real Sonarr/Radarr, fix parser or custom-format regressions, get the change independently reviewed, and report. Use this whenever TRaSH-Guides changed custom formats or profiles, a new Sonarr v4 / Radarr release is out, quality presets log "custom format(s) that failed to compile", TestParityWithRecordedOracle or TestBundledFormatsCompile fails, mediastorm picks or scores a release differently from Sonarr/Radarr, or someone asks whether the quality presets still match TRaSH - even if they don't say "parity".
---

# Arr parity refresh

mediastorm evaluates releases the way Sonarr and Radarr do - parser,
quality, languages, release group, custom formats, profile scores - so TRaSH
custom formats and profiles work unchanged. Nothing in the repo changes when
the outside world moves, which is why this drifts silently:

- **TRaSH-Guides changes weekly.** At runtime mediastorm fetches TRaSH
  `master` (`services/qualityprofiles/sources.go`), so a new custom format
  the engine can't compile reaches users immediately. The quality presets
  then rank *without* that format and only log `[quality-presets] ...
  failed to compile`. A left-out format with a negative score changes what
  passes.
- **Sonarr/Radarr change their parser.** The recorded oracle answers
  (`oracleVersion` in `internal/arr/testdata/parity/*.json.gz`) age; newer
  versions parse some titles differently, and users compare against those.
- **The bundled snapshot** (`internal/trash/bundle/trash-guides.tar.gz`) is
  the offline fallback and the base of the parity tests. It and both
  fixtures must come from the same TRaSH commit - `TestParityWithRecordedOracle`
  compares the strings exactly and refuses otherwise.

The flow is **quick check → (if needed) full refresh → fix → review →
report**. The independent review is part of every refresh, not optional.

`tools/arrparity/README.md` documents the mechanics (commands, title lists,
licensing). Read it first; this skill is the judgement around it.

**Licensing is the hard rule.** Sonarr and Radarr are GPL-3.0; mediastorm's
engine is written from their *observable behaviour* and verified against a
running instance. Never copy or paraphrase their source code into the repo,
and never commit titles extracted from their tests (`extract_corpus.js`
output) or fixtures built from them. Reading their source to understand a
behaviour is fine; the fix is written fresh and proven by parity
observations. TRaSH-Guides is MIT (`internal/trash/bundle/LICENSE`); if its
licence ever changes, stop and tell the user.

## 0. Orient

- Project instructions: `CONTRIBUTING.md`, and any `AGENTS.md` /
  `CLAUDE.md` in the repo **and parent folders** (often untracked) -
  branch, commit and test rules there win.
- Code: `internal/arr/app.go` (package doc), `parse*.go`,
  `customformat.go` (custom-format regexes compile with
  `github.com/dlclark/regexp2`, a .NET-compatible engine, so lookbehind and
  inline flags work; the remaining risk is where regexp2 and .NET differ,
  e.g. Unicode classes or rare constructs), `profile.go`, `parity.go`;
  `internal/arr/parity_test.go` (thresholds per app and field,
  `TestBundledFormatsCompile`); `internal/trash/`; `tools/arrparity/`.
- Current state, all from the repo:
  - bundle commit: `tar -xzOf internal/trash/bundle/trash-guides.tar.gz json/COMMIT`
  - fixtures: `gzip -dc internal/arr/testdata/parity/sonarr.json.gz | head`
    (`oracleVersion`, `trashCommit`), same for `radarr`.
- Targets: TRaSH-Guides `master` HEAD (full 40-character SHA), latest
  stable Sonarr v4 and Radarr releases (GitHub releases of Sonarr/Sonarr
  and Radarr/Radarr; not `develop`/nightly). Note the dates.

**Where things run:** `tools/arrparity` and the tests in `internal/arr` and
`internal/trash` have no cgo dependency - `CGO_ENABLED=0 go run
./tools/arrparity ...` and `go test ./internal/arr ./internal/trash` work
natively wherever Go is installed. Only the full backend suite may need the
project's documented Docker command. `gen_corpus.js` needs Node.

## 1. Quick check - no oracle needed

`chore-audit` runs this monthly. It catches what hurts users today and
tells you how big the job is.
`go run ./tools/chores` (from `backend/`) shows step 1's versions next to
the bundle's and fixtures' in one pass.

1. Current targets: TRaSH-Guides `master` SHA
   (`git ls-remote https://github.com/TRaSH-Guides/Guides refs/heads/master`)
   and the latest Sonarr and Radarr releases (GitHub releases API). A
   Sonarr/Radarr release newer than the fixtures' `oracleVersion` means a
   full refresh is due, whatever the rest shows. If the TRaSH SHA equals
   the bundle commit, skip steps 2-4.
2. Download TRaSH-Guides at that SHA
   (`https://codeload.github.com/TRaSH-Guides/Guides/tar.gz/<sha>`) into a
   scratch directory and extract only the JSON:
   `tar -xzf guides.tgz --wildcards '*/docs/json/*'`. This download needs
   no extra approval - it is MIT data that mediastorm itself fetches at
   runtime.
3. Run `report` once per app (it compiles only the fixture's app):
   ```
   go run ./tools/arrparity report -fixture internal/arr/testdata/parity/sonarr.json.gz -trash <G>/docs/json -show 0
   go run ./tools/arrparity report -fixture internal/arr/testdata/parity/radarr.json.gz -trash <G>/docs/json -show 0
   ```
   Every format that fails to compile prints a `compile: ...` line - those
   are the formats live users are ranking without right now. The
   custom-format rate against the old oracle measures the TRaSH drift:
   new or changed formats show as mismatches until a recapture.
4. Skim `git diff` of `docs/json/{sonarr,radarr}/cf/*.json` between the
   bundle commit and the target (both downloaded, or via the GitHub
   compare view) for new `implementation` types, new fields or unusual
   regex constructs.

Record `ok` in `CHORES.md` and stop when there are no `compile:` lines, the
custom-format rate stays at or above its threshold in `parity_test.go`, and
no Sonarr/Radarr release is newer than the oracles. Otherwise record
`update needed` and go on (if a full run is what you were asked to do).

## 2. Full refresh

Follow the README's "Refreshing after a TRaSH update" with these notes:

- **Oracle instances:** disposable Sonarr v4 and Radarr with an empty data
  directory and no real library - official release binaries or images
  such as `lscr.io/linuxserver/sonarr` / `lscr.io/linuxserver/radarr`.
  These are third-party programs: get the user's OK before downloading and
  running them, saying what and from where. Publish their ports (e.g.
  `-p 8989:8989`, `-p 7878:7878`) and point arrparity at
  `http://127.0.0.1:<port>`. Read the API key from `<data>/config.xml`.
- **A fresh instance for every capture.** `push-formats` matches formats by
  name and never deletes; a reused instance keeps formats TRaSH renamed or
  removed, which add false matches to the capture. Remove the instances
  and their data afterwards.
- **One commit string everywhere:** `bundle -commit <sha>` and
  `capture -trash-commit <sha>` take the identical full 40-character SHA.
  Omitting `-trash-commit` records an empty commit and the test fails.
- Regenerate `*-synthetic.txt` with `gen_corpus.js` only if TRaSH's release
  group lists changed meaningfully (it's deterministic). Keep
  `*-handpicked.txt` and add titles for every new edge case you fix.
- `go test ./internal/arr ./internal/trash -v -run 'Parity|Compile'` prints
  the new rates.

## 3. Fix regressions

For each field below its threshold, group the mismatches
(`report -field <f> -tsv`; note that `compile:` lines also go to stdout
and mix into the TSV - filter them out) and fix the cause in the parser or
custom-format engine, not the symptom:

- Write the fix from the observed behaviour (oracle answers across many
  titles), add the deciding titles to `*-handpicked.txt`, and recapture so
  the fixture contains them.
- Keep German/multi-language handling in view - it is the corpus' emphasis
  and the most common real-world mismatch (`German DL`, `ML`, dual audio).
- A threshold in `parity_test.go` moves only with a written reason in the
  code comment and the commit message (e.g. an oracle bug mediastorm
  deliberately doesn't copy). Never lower one just to go green.
- If the new Sonarr/Radarr deliberately changed behaviour, follow it and
  say so in the commit; mediastorm matches current releases.
- Update the version text that names the oracles:
  `tools/arrparity/README.md` (the Sonarr/Radarr versions the fixtures
  record), the comment above `parityThresholds` in `parity_test.go`, and
  the `internal/arr/app.go` package doc if the supported major versions
  changed.

Then run the full backend suite the way the project documents it (vet,
all tests incl. opt-in end-to-end ones, gofmt), not just `internal/arr`:
`services/indexer` and `services/qualityprofiles` tests build presets on
top of the bundle and fail when scores or format IDs move. Update those
only for real reasons and say which.

## 4. Review

Part of every refresh, including small ones. You wrote the fixes against
the mismatches you looked at; a reviewer that didn't see your reasoning
finds the ones you explained away. Hand the change to a fresh reviewer
agent (strongest available model). Give it the diff, the bundle and fixture
commits/versions before and after, the `report` outputs, and this task:

*"Review this update of mediastorm's Sonarr/Radarr-compatible release
evaluation. (1) For every parser/engine change, find titles where it now
disagrees with the recorded oracle or with Sonarr/Radarr's documented
behaviour, and regressions in other fields. (2) Check every threshold
change has a sound written reason. (3) Check that no Sonarr/Radarr source
code (GPL-3.0) was copied or closely paraphrased, and that no titles or
fixtures extracted from their tests are committed. (4) Check the bundle and
both fixtures share one full TRaSH commit, and that changed preset tests
changed for real reasons. Report concrete evidence (file:line, title,
field)."*

Don't give it your own assessment - an independent read is the point. Fix
real findings with a handpicked title or test each and fold them into the
matching commit; note rejected findings with the reason. If the fixes were
substantial, run the review once more on the result.

## 5. Commit and report

Commits, one theme each: engine fixes (with their handpicked titles), then
"refresh TRaSH snapshot and parity fixtures (<short sha>, Sonarr x /
Radarr y)". Follow the project's commit rules; don't push unless asked.

Tell the user, in their language:

- before → after: TRaSH commit and date, Sonarr/Radarr oracle versions;
- quick-check result - formats that failed to compile against live TRaSH
  (those already affected users);
- parity rates per field before/after, fixes made, threshold changes with
  reasons;
- the review's findings and what was done with each;
- what wasn't done (e.g. no oracle run because downloads weren't approved).

Finally, update this chore's row in `CHORES.md` (repo root): *Last checked*,
*Result*, *State found*, and *Last full run* if this was a full run - in
the same commit as the work, or in a small commit of its own when the run
changed nothing else.
