# Vendored nntppool v2.3.2 (patched)

Copy of `github.com/javi11/nntppool/v2@v2.3.2` (tests and fixtures removed),
wired in via the `replace` directive in `backend/go.mod`.

Patch: `pkg/nntpcli/connection.go` `Ping()` expects `111` for `DATE`
(RFC 3977 §7.1). Upstream expects `200`, so the pool's provider health check
fails on every compliant server and marks all providers offline every cycle.

Patch: `pkg/nntpcli/decoder.go` `incrementalDecoder` stopped at the yEnc
`\r\n=y` control sequence (`rapidyenc.EndControl`) and never consumed the rest
of the `=yend ...` line or the `.\r\n` terminator. When the trailer arrived in
a later TCP read it stayed on the connection, so the next BODY on that pooled
connection failed with `invalid response code: end size=...` / `short
response:` and slow segments stalled playback into stream migration. The
decoder now drains through the terminator (`drainToTerminator`) and surfaces a
drain failure so the connection is discarded. Test:
`pkg/nntpcli/decoder_drain_test.go`.

Patch: provider choice (`load_mode.go`, `GetConnection`, `Body` timing).
`Config.LoadMode` `balanced` asks first the primary expected to deliver
soonest: (connections in use + 1) x its recent time per MB (moving average
of successful `Body` downloads) / its connection limit / (1 - its miss
rate from 430s, errors and failed dials, capped at 20x), rotating on ties;
measurements fade with age (one-minute time constant),
with backups after the primaries; `fill` (default) keeps list order as
upstream. `SetLoadMode` switches it on a live pool. When every provider is
full, `GetConnection` now waits on all of them and takes the first
connection that frees up; upstream waited on the first provider only.

Drop this directory and the `replace` once upstream ships these fixes.
