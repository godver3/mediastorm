# Jellyfin conformance fixtures

`TestConformance` (`../../conformance_test.go`) replays requests that were
recorded against a real Jellyfin server on the bridge and compares the JSON
shapes of the answers: field names, JSON types, null vs. present, list vs.
object, plus a few enum-like values clients branch on. It also checks the
bridge's answers against the server's OpenAPI document: non-nullable
properties without a default must be present and enum values must be known,
because the Kotlin SDK (Android TV) fails to decode a response otherwise.

- `fixtures/*.json`: one recorded case each: the request (method, path with
  placeholders such as `{movie}`, client style, body), the documented
  response type (`schema`), the status and the normalised response.
- `requests/*.json`: PlaybackInfo bodies with a jellyfin-web (Firefox) and an
  Android TV device profile, modelled on the clients' profile builders.
- `openapi.json`: the part of Jellyfin's `/api-docs/openapi.json` the test
  needs (non-nullable properties, property types, enum values).
- `record.go`, `record.sh`: the recorder. Neither is built or run by
  `go test` (`record.go` has `//go:build ignore`, and `testdata` is ignored
  by the go tool).

Recorded from `jellyfin/jellyfin:12.4.20261026-211555` (Jellyfin 12.4.0,
the version the bridge reports) with a generated library: one movie (two AAC
tracks, an embedded and an external SubRip subtitle, chapters, NFO, artwork)
and one series with a season and two episodes. The user has a favourite
movie with a resume position and a played first episode.

Responses are normalised: IDs, tags and tokens become placeholders
(`<movie>`, `<id-7>`), dates `2000-01-01T00:00:00.0000000Z`, addresses
`192.0.2.10`; arrays longer than 8 entries are cut to 3.

## Re-recording

Needs Docker and Git Bash (or any bash). From this directory:

    ./record.sh

It creates an internal (offline) network, three volumes and a Jellyfin
container, all named `conf-*`, generates the media with the image's FFmpeg,
completes the startup wizard with a random admin password, records, and
removes everything again. Nothing is published on a host port. To keep the
server for experiments: `./record.sh up`, then `./record.sh record` (as
often as needed) and finally `./record.sh down`.

Another image: `JELLYFIN_IMAGE=jellyfin/jellyfin:<tag> ./record.sh`. New
cases go into the `cases` list in `record.go`. After re-recording, run the
test: new differences either get fixed in the bridge or listed in
`confAllowlist` (does not matter, with the reason) or `confKnownGaps`
(matters; logged, not failed). Entries that no longer match anything are
logged and can be removed.
