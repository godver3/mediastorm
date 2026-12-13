# Maintenance chores

Recurring work that nothing in the repo reminds anyone of: the outside world
(Jellyfin, TRaSH-Guides, Sonarr/Radarr, AI providers, upstream libraries)
moves, and mediastorm drifts until something breaks. Each chore has a skill
in `.agents/skills/`; `chore-audit` runs the quick checks of the chores that
are due and reports what needs work.

**Keeping this file current:** every run of a chore skill - a full run or
just its quick check - updates its row: *Last checked* (ISO date),
*Result*, *State found* (versions, commits, counts, so the next run knows
where to start), and *Last full run* when the full chore was done. Commit
it with the work, or on its own when the run changed nothing else.

*Result* is one of `ok`, `update needed`, `decision needed`, `not run`.
A date marked `(manual)` was a check by hand, not the skill's quick check:
`chore-audit` treats such rows as due.

| Chore | Skill | Interval | Also run when | Last checked | Last full run | Result | State found |
|---|---|---|---|---|---|---|---|
| Jellyfin Bridge compatibility | `chore-jellyfin-bridge-update` | 3 months | a new Jellyfin server or Android TV release; clients warn about the server version; `[jellyfin-bridge] unhandled` in logs | 2026-12-09 | 2026-12-09 | ok | bridge reports 12.4.0, `SupportedMajor` 12; targets Jellyfin server/web 12.4 (2026-10-26), Android TV 0.20.2 (2026-12-07, Kotlin SDK 1.8.12); not verified with live clients; open: playlist reorder, live timer push messages, SeriesDatePlayed sort, embedded ASS fonts |
| TRaSH / Sonarr / Radarr parity | `chore-arr-parity-refresh` | 1 month | a Sonarr/Radarr release; `failed to compile` in quality preset logs; parity tests fail | 2026-12-09 | 2026-12-09 | ok | bundle and fixtures TRaSH d65a3014a7e4; oracles Sonarr 4.0.20.3014, Radarr 7.0.3.10918; parity unchanged (Sonarr CF 99.94%, Radarr CF 99.87%, edition 98.44%); 0 compile errors |
| Default AI models | `chore-ai-model-defaults-refresh` | 3 months | a provider announces a retirement; AI recommendations fail | 2026-12-09 | 2026-12-09 | ok | defaults: Gemini `gemma-4-26b-a4b-it`, OpenAI `gpt-6-luna`, Anthropic `claude-haiku-5-5` (not before 2027-10-07), OpenRouter `~openai/gpt-luna-latest`, NanoGPT `openai/gpt-6-luna`, LinkAPI `gpt-6-luna` (unverified, API unreachable); checked against provider docs only, no live calls; next known retirement: none announced for the defaults |
| nntppool | `chore-nntppool-sync` | 3 months | an nntppool release; Usenet pool changes | 2026-12-10 | 2026-12-10 | ok | moved from the v2.3.2 fork to upstream v5.0.2 (newest; no v6) with mediastorm's dispatcher in internal/usenetpool, one v5 client per provider; the v5 assumptions in the skill checked against v5.0.2; end-to-end tests under -race; no real provider test yet |
| Dependencies | `chore-dependency-update` | 1 month (quick check), 3 months (update batch) | govulncheck or npm audit findings; a Go module, npm package or Rust crate needs a fix | 2026-12-10 | 2026-12-10 | ok | security fixes merged in godver3/mediastorm#150: Go 1.26.12, x/* and compression modules, openpgp moved to ProtonMail go-crypto - govulncheck clean; npm audit 0 (vitest 4.1.12); cargo audit only unmaintained warnings (chrono, paste), OSV clean after block-buffer 0.12.2 and mainline 8. Routine updates not applied yet: Go modules, database and auth (pgx, goose, go-pkgz/auth, go-sqlite3), usenet libraries, web dependencies, web majors (Vite 8, vitest 5, ESLint 10, TS 6). Waiting: rapidyenc (newest needs Go 1.27), TypeScript 7 (typescript-eslint supports <6.1) |
| Image pins | `chore-dependency-update` | 1 month | yt-dlp/YouTube downloads fail; a security advisory for OpenSSL, FFmpeg or a base image; the stealth reference stack moves | 2026-12-10 | 2026-12-10 | decision needed | decisions: Debian trixie for the base images (bookworm LTS to 2028-06-30); jellyfin-ffmpeg 8 (newest 7.1.x pinned); Windows Python 3.12 -> 3.14 (3.12 security-only, no embed zips); GPAC v2.4.0 -> v26 (its CVEs are in the NHML demuxer ccextractor does not use; needs a real caption test). In #150: base digests (2026-12-09), OpenSSL 3.5.10, comskip FFmpeg 5.1.11, Windows PostgreSQL 16.16, pillow 13.0.0, soupsieve 4.1.4, certifi 2026.11.20. Proposed updates: deno 2.9.9, subliminal 2.8.0, comskip to a newer commit, BtbN 2026-11-30 build; Node 26 for the web builder (Node 22 support ends 2027-04-30); pin the .NET SDK image by digest |
| Stealth proxy fingerprint | `chore-stealth-proxy-refresh` | 3 months | a Prowlarr/Radarr release; an opted-in indexer rejects stealth traffic; the proxy .NET/OpenSSL pin is bumped | 2026-12-09 | 2026-12-09 | ok | UA defaults Prowlarr 3.1.0.5799 / Radarr 7.0.3.10918 (latest stable) with OS `(alpine 3.24.4)`, as real LinuxServer.io Prowlarr and Radarr report themselves (was ubuntu 24.04); golden search leg recaptured from real Prowlarr 3.1.0.5799 (alpine 3.24.4, OpenSSL 3.5.10): JA4/JA4H/Akamai unchanged, resumed JA4 added; grab shape confirmed on a real Radarr automatic grab (UA + accept-encoding; interactive grabs add traceparent); proxy built from backend/Dockerfile verified live on both legs (verify-live.sh), resumed the TLS session on run 2 like the real stack; re-verified the same way after the pin moved to OpenSSL 3.5.10 (both legs and resumption match); Prowlarr search query-parameter order not re-checked |
