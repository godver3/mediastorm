package jellyfinbridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/services/playback"
)

// TestConformance replays requests recorded against a real Jellyfin 12.4
// server (testdata/conformance, see its README) on the bridge and compares
// the JSON shapes of the answers:
//
//   - a field Jellyfin sends (non-null) that the bridge leaves out or sends as
//     null fails, unless confAllowlist explains why it does not matter;
//   - a different JSON type (string vs number, array vs object, ...) fails;
//   - an array Jellyfin fills that the bridge sends empty fails (there is
//     nothing to compare its elements with);
//   - for a few enum-like fields clients branch on (confValueKeys), a value
//     Jellyfin sends consistently must be the bridge's value too;
//   - independently of the sample, every non-nullable property without a
//     default of the documented response type (testdata/conformance/openapi.json)
//     must be present and every enum value known: the Kotlin SDK (Android TV)
//     is generated from that document and fails to decode the whole response
//     otherwise.
//
// Extra bridge fields are fine. Differences the bridge has today are listed
// in confKnownGaps and only logged; fixing one makes its entry stale, which
// the test reports so the entry can go.
func TestConformance(t *testing.T) {
	dir := filepath.Join("testdata", "conformance")
	api := loadConfAPI(t, filepath.Join(dir, "openapi.json"))
	files, err := filepath.Glob(filepath.Join(dir, "fixtures", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures in %s: %v", dir, err)
	}
	h := newConformanceHarness(t)
	used := map[string]int{}
	var gapsSeen []string

	for _, file := range files {
		fx := loadConfFixture(t, file)
		t.Run(fx.Case, func(t *testing.T) {
			issues := h.run(t, dir, fx, api)
			for _, is := range issues {
				id := fx.Case + " " + is.path + " " + is.kind
				if reason, pattern := matchConf(confAllowlist, id); pattern != "" {
					used[reason]++
					continue
				}
				if reason, pattern := matchConf(confKnownGaps, id); pattern != "" {
					used[reason]++
					gapsSeen = append(gapsSeen, id+": "+reason)
					continue
				}
				t.Errorf("%s: %s", id, is.msg)
			}
		})
	}

	sort.Strings(gapsSeen)
	for _, g := range gapsSeen {
		t.Logf("known gap: %s", g)
	}
	// An entry whose patterns no longer match anything can go.
	stale := map[string]bool{}
	for _, list := range []map[string]string{confAllowlist, confKnownGaps} {
		for _, reason := range list {
			if used[reason] == 0 && !stale[reason] {
				stale[reason] = true
				t.Logf("entry no longer needed (nothing matches): %q", reason)
			}
		}
	}
}

// confValueKeys are compared by value: clients branch on them.
var confValueKeys = map[string]bool{
	"Type": true, "MediaType": true, "IsFolder": true, "CollectionType": true,
	"LocationType": true, "VideoType": true, "Protocol": true,
	"SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": true,
	"TranscodingSubProtocol": true, "IsInfiniteStream": true, "RequiresOpening": true,
	"MessageType": true, "ProductName": true, "Version": true, "StartupWizardCompleted": true,
}

// Allowlist and known gaps: keys are "<case> <path> <kind>" patterns where
// "*" matches any text (see confIssue for the kinds); several keys can share
// a reason.
type confEntry struct {
	reason   string
	patterns []string
}

func confList(entries ...confEntry) map[string]string {
	out := map[string]string{}
	for _, e := range entries {
		for _, p := range e.patterns {
			out[p] = e.reason
		}
	}
	return out
}

// confFields expands "<case> <path>.<field> <kind>" for several fields.
func confFields(cases, path, kind string, fields ...string) []string {
	var out []string
	for _, f := range fields {
		out = append(out, cases+" "+path+"."+f+" "+kind)
	}
	return out
}

// confBeforePlayback are the item and list cases (not PlaybackInfo).
var confBeforePlayback = []string{"item_*", "items_*", "shows_*", "useritems_*"}

func confUnresolved() []string {
	var out []string
	for _, c := range confBeforePlayback {
		out = append(out, confFields(c, "*", "missing", "HasSubtitles", "Container", "Width", "Height", "MediaStreams", "Chapters",
			"MediaSources[].Size", "MediaSources[].Bitrate", "MediaSources[].RunTimeTicks", "MediaSources[].DefaultAudioStreamIndex", "MediaSources[].DefaultSubtitleStreamIndex")...)
		out = append(out, confFields(c, "*", "value", "MediaSources[].SupportsDirectPlay", "MediaSources[].SupportsDirectStream")...)
		out = append(out, c+" *.MediaSources[].MediaStreams empty")
	}
	return out
}

// confAllowlist: differences that do not matter to clients.
var confAllowlist = confList(
	confEntry{"server file path: the bridge streams resolved releases and has no files to show",
		[]string{"* *.Path missing"}},
	confEntry{"by design the bridge resolves a release only in PlaybackInfo; before that it knows no file, container, streams, chapters or direct-play support, and clients take those from PlaybackInfo",
		confUnresolved()},
	confEntry{"metadata editor state (admin only); the bridge has no metadata editor",
		[]string{"* *.LockData missing", "* *.LockedFields absent-empty"}},
	confEntry{"not read by jellyfin-web 12.4 or Android TV",
		confFields("*", "*", "missing", "Etag", "DateLastMediaAdded", "SeriesStudio", "SessionInfo")},
	confEntry{"Jellyfin sends an empty string; no client reads it",
		[]string{"* *.OperatingSystem missing"}},
	confEntry{"Jellyfin sends an empty string; the settings page reads absent the same way",
		[]string{"* *.Configuration.SubtitleLanguagePreference missing"}},
	confEntry{"absent: jellyfin-web falls back to offering the version picker, which is what the bridge wants",
		[]string{"* *.EnableMediaSourceDisplay missing"}},
	confEntry{"absent counts as 0; the bridge has no local trailers or extras (remote trailers are in RemoteTrailers)",
		[]string{"* *.LocalTrailerCount missing", "* *.SpecialFeatureCount missing"}},
	confEntry{"absent means false: the bridge offers neither deleting nor downloading these items",
		[]string{"* *.CanDelete missing", "* *.CanDownload missing"}},
	confEntry{"nullable list Jellyfin fills whenever the field is requested; jellyfin-web 12.4 and Android TV treat absent like empty",
		confFields("*", "*", "absent-empty", "Tags", "Taglines", "ProviderIds", "Trickplay", "AirDays", "RemoteTrailers", "Studios", "People", "GenreItems", "Genres", "ExternalUrls", "Chapters")},
	confEntry{"optional: clients show a plain placeholder instead of a blurred preview while images load",
		[]string{"* *.ImageBlurHashes missing"}},
	confEntry{"deliberate: the anonymous user list shows names only, not account settings (TestPublicUsersList)",
		confFields("users_public", "$[]", "missing", "Policy", "Configuration", "LastLoginDate", "LastActivityDate")},
	confEntry{"admin dashboard only",
		[]string{"sessions $[].RemoteEndPoint missing", "authenticate_* $.SessionInfo.RemoteEndPoint missing"}},
	confEntry{"the bridge does not support remote control; without Capabilities clients do not offer its sessions as targets",
		[]string{"sessions $[].Capabilities missing", "authenticate_* $.SessionInfo.Capabilities missing"}},
	confEntry{"the SDK defaults it (None/Unknown); the bridge sends the video range on video streams, where clients read it",
		confFields("*", "*.MediaStreams[]", "missing", "AudioSpatialFormat", "VideoRange", "VideoRangeType")},
	confEntry{"server-translated labels; jellyfin-web 12.4 and Android TV build their own from Language, IsDefault and IsExternal",
		confFields("*", "*.MediaStreams[]", "missing", "LocalizedDefault", "LocalizedExternal", "LocalizedForced", "LocalizedHearingImpaired", "LocalizedLanguage", "LocalizedOriginal", "LocalizedUndefined")},
	confEntry{"codec details shown only in jellyfin-web's media info dialog",
		confFields("*", "*.MediaStreams[]", "missing", "TimeBase", "IsAVC", "NalLengthSize", "RefFrames", "ReferenceFrameRate", "IsAnamorphic", "AspectRatio")},
	confEntry{"absent means a server-relative DeliveryUrl, which the bridge's subtitle URLs are",
		[]string{"* *.MediaStreams[].IsExternalUrl missing"}},
	confEntry{"intentional: without a subtitle picked by mediastorm the bridge leaves the default to the client (playback.go)",
		[]string{"playbackinfo_* $.MediaSources[].DefaultSubtitleStreamIndex missing"}},
	confEntry{"the bridge always adds an HLS TranscodingUrl as fallback; with SupportsDirectPlay Android TV plays the file and ignores it",
		[]string{"playbackinfo_androidtv $.MediaSources[].TranscodingSubProtocol value"}},
	confEntry{"Jellyfin lists the recently added episodes, the bridge the recently added series: both are valid Latest results that clients render",
		[]string{"items_latest_shows_androidtv $[].Type value"}},
	confEntry{"genres are not playable: the SDK defaults MediaType to Unknown; without an image the card uses the default shape",
		confFields("genres", "$.Items[]", "missing", "MediaType", "PrimaryImageAspectRatio")},
	confEntry{"counts of music, trailers and TV programs, all 0 in a movie library",
		confFields("genres", "$.Items[]", "missing", "AlbumCount", "ArtistCount", "SongCount", "MusicVideoCount", "ProgramCount", "TrailerCount")},
)

// confKnownGaps: differences the bridge has today that may matter to
// clients. Fixing one makes its entry stale (logged); remove it then.
var confKnownGaps = confList(
	confEntry{"no parental rating values in /Items/Filters: the filter dialog offers no rating filter",
		[]string{"items_filters $.OfficialRatings empty"}},
	confEntry{"no audio/subtitle languages in /Items/Filters2: jellyfin-web's library filter offers no language filters",
		[]string{"items_filters2 $.AudioLanguages missing", "items_filters2 $.SubtitleLanguages missing",
			"items_filters2 $.AudioLanguages empty", "items_filters2 $.SubtitleLanguages empty"}},
	confEntry{"/Persons is always empty: jellyfin-web's search shows no people",
		[]string{"persons $.Items empty"}},
	confEntry{"MediaStream.IsOriginal is non-nullable without a default in 12.4: a Kotlin SDK generated from 12.4 fails to decode PlaybackInfo",
		[]string{"* *.MediaStreams[].IsOriginal required", "* *.MediaStreams[].IsOriginal missing"}},
	confEntry{"no Chromecast receivers: jellyfin-web offers no receiver choice in its playback settings",
		[]string{"system_info $.CastReceiverApplications empty", "* *.Configuration.CastReceiverId missing"}},
	confEntry{"no IMDb/TMDB links on detail pages (jellyfin-web's Links row)",
		[]string{"* *.ExternalUrls missing"}},
	confEntry{"details lack tagline, original title, production country and critic rating, which mediastorm's metadata could provide",
		confFields("*", "*", "missing", "Taglines", "OriginalTitle", "ProductionLocations", "CriticRating")},
	confEntry{"no ParentId on movies, series and views: clients cannot navigate from an item to its library",
		[]string{"* *.ParentId missing"}},
	confEntry{"no DisplayPreferencesId on movies and episodes (the bridge sets it on series and views only)",
		[]string{"* *.DisplayPreferencesId missing"}},
	confEntry{"episodes lack the parent (series) poster reference that cards fall back to",
		[]string{"* *.ParentPrimaryImageItemId missing", "* *.ParentPrimaryImageTag missing"}},
	confEntry{"views carry no ChildCount",
		[]string{"* *.ChildCount missing"}},
	confEntry{"series and seasons carry no RecursiveItemCount: jellyfin-web's cards show no episode count",
		[]string{"* *.RecursiveItemCount missing"}},
	confEntry{"series carry no PlayedPercentage/UnplayedItemCount: no progress or unwatched badge on series cards",
		[]string{"* *.UserData.PlayedPercentage missing", "* *.UserData.UnplayedItemCount missing"}},
	confEntry{"items built from lists and progress records (Resume, Next Up, Latest, search, seasons, views) carry only what those records store: cards and Android TV's info row show less",
		confFields("*", "*", "missing", "CommunityRating", "OfficialRating", "PremiereDate", "ProductionYear", "RunTimeTicks", "Overview", "Genres", "GenreItems", "Status", "DateCreated")},
)

// --- fixtures -----------------------------------------------------------------

type confFixture struct {
	Case     string          `json:"case"`
	Method   string          `json:"method"`
	Path     string          `json:"path"`
	Client   string          `json:"client"`
	Auth     bool            `json:"auth"`
	Body     json.RawMessage `json:"body"`
	BodyFile string          `json:"bodyFile"`
	Schema   string          `json:"schema"`
	Status   int             `json:"status"`
	Response json.RawMessage `json:"response"`
}

func loadConfFixture(t *testing.T, path string) confFixture {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fx confFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if fx.Case == "" || fx.Path == "" {
		t.Fatalf("%s: incomplete fixture", path)
	}
	return fx
}

// confAPI is the reduced OpenAPI document written by record.go.
type confAPI struct {
	Schemas map[string]struct {
		Required []string          `json:"required"`
		Props    map[string]string `json:"props"`
	} `json:"schemas"`
	Enums map[string][]string `json:"enums"`
}

func loadConfAPI(t *testing.T, path string) *confAPI {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var api confAPI
	if err := json.Unmarshal(raw, &api); err != nil {
		t.Fatal(err)
	}
	return &api
}

// matchConf returns the reason and pattern of the first entry matching id.
func matchConf(list map[string]string, id string) (string, string) {
	patterns := make([]string, 0, len(list))
	for p := range list {
		patterns = append(patterns, p)
	}
	sort.Strings(patterns)
	for _, p := range patterns {
		if globMatch(p, id) {
			return list[p], p
		}
	}
	return "", ""
}

// globMatch matches s against a pattern where "*" stands for any text.
func globMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(s, part)
		if i < 0 {
			return false
		}
		s = s[i+len(part):]
	}
	return strings.HasSuffix(s, parts[len(parts)-1])
}

// --- bridge side ----------------------------------------------------------------

// confClients mirror the headers record.go sends.
var confClients = map[string]string{
	"web":       `MediaBrowser Client="Jellyfin Web", Device="Firefox", DeviceId="conformance-web-device", Version="12.4.0"`,
	"androidtv": `MediaBrowser Client="Android%20TV", Device="SHIELD%20Android%20TV", DeviceId="conformance-androidtv-device", Version="0.20.2"`,
}

type confHarness struct {
	*harness
	vars   map[string]string // placeholder -> bridge value
	tokens map[string]string // client -> token
}

// conformanceMetadata enriches the shared fakes so items carry what the
// recorded library has: genres, cast, a studio, artwork, ratings.
type conformanceMetadata struct{ fakeMetadata }

func (conformanceMetadata) enrich(t *models.Title) {
	t.Overview = "A title used by the conformance test."
	t.Genres = []string{"Drama", "Comedy"}
	t.Certification = "PG-13"
	t.Network = "Conformance Network"
	t.Poster = &models.Image{URL: "https://image.tmdb.org/t/p/w500/poster.jpg", Type: "poster"}
	t.Backdrop = &models.Image{URL: "https://image.tmdb.org/t/p/w1280/backdrop.jpg", Type: "backdrop"}
	t.Credits = &models.Credits{Cast: []models.CastMember{{ID: 6384, Name: "Alice Actor", Character: "Herself", ProfileURL: "https://image.tmdb.org/t/p/w185/alice.jpg"}}}
	if t.Year == 0 {
		t.Year = 2020
	}
	t.ReleaseDate = fmt.Sprintf("%d-05-01", t.Year)
	t.OriginalName = t.Name
	t.CountryCode = "DE"
	t.LifecycleStatus = "Continuing"
	t.Ratings = []models.Rating{{Source: "imdb", Value: 7.5, Max: 10}, {Source: "tomatoes", Value: 80, Max: 100}}
}

func (m conformanceMetadata) MovieDetails(ctx context.Context, q models.MovieDetailsQuery) (*models.Title, error) {
	t, err := m.fakeMetadata.MovieDetails(ctx, q)
	if t != nil {
		m.enrich(t)
	}
	return t, err
}

func (m conformanceMetadata) SeriesInfo(ctx context.Context, q models.SeriesDetailsQuery) (*models.Title, error) {
	t, err := m.fakeMetadata.SeriesInfo(ctx, q)
	if t != nil {
		m.enrich(t)
	}
	return t, err
}

func (m conformanceMetadata) SeriesDetails(ctx context.Context, q models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	d, err := m.fakeMetadata.SeriesDetails(ctx, q)
	if d != nil {
		m.enrich(&d.Title)
		for i := range d.Seasons {
			for j := range d.Seasons[i].Episodes {
				ep := &d.Seasons[i].Episodes[j]
				ep.Overview = "An episode."
				ep.Runtime = 42
				ep.Image = &models.Image{URL: "https://image.tmdb.org/t/p/w300/still.jpg", Type: "still"}
			}
		}
	}
	return d, err
}

// installConformanceMedia makes every stream look like the recorded file: H.264
// 320x180, an English stereo and a German 5.1 AAC track, an English SubRip
// subtitle and two chapters.
func installConformanceMedia(h *harness) {
	hd := &h.srv.deps.Handlers
	hd.PrequeueStatus = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, playback.PrequeueStatusResponse{
			PrequeueID: "pq1", Status: playback.PrequeueStatusReady, StreamPath: "/webdav/Conformance.Movie.2020.mkv",
			FileSize: 429195, Duration: 10.02, SelectedAudioTrack: 1, SelectedSubtitleTrack: -1,
			AudioTracks: []playback.AudioTrackInfo{
				{Index: 1, Codec: "aac", Profile: "LC", Language: "eng", Title: "English Stereo"},
				{Index: 2, Codec: "aac", Profile: "LC", Language: "ger", Title: "Deutsch 5.1"},
			},
			SubtitleTracks: []playback.SubtitleTrackInfo{{Index: 0, AbsoluteIndex: 3, Language: "eng", Codec: "subrip"}},
		})
	}
	hd.ProbeVideo = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"durationSeconds":10.02,"formatBitRate":342568,
			"videoStreams":[{"index":0,"codecName":"h264","width":320,"height":180,"pixFmt":"yuv420p","profile":"High","level":12,"avgFrameRate":"24/1"}],
			"audioStreams":[{"index":1,"codecName":"aac","channels":2,"sampleRate":44100,"bitRate":192000,"channelLayout":"stereo","profile":"LC","language":"eng","title":"English Stereo"},
				{"index":2,"codecName":"aac","channels":6,"sampleRate":44100,"bitRate":320000,"channelLayout":"5.1","profile":"LC","language":"ger","title":"Deutsch 5.1"}],
			"subtitleStreams":[{"index":3,"codecName":"subrip","language":"eng"}],
			"chapters":[{"title":"Opening","start":0,"end":5},{"title":"Ending","start":5,"end":10}]}`)
	}
}

// newConformanceHarness builds a bridge whose profile sees what the recorded
// user saw: one movie (a favourite with a resume position), one series with a
// season and two aired episodes (Next Up points at the second), a person and
// a genre.
func newConformanceHarness(t *testing.T) *confHarness {
	t.Helper()
	h := newHarness(t, config.JellyfinBridgeSettings{ShowUserList: true})
	h.srv.deps.Metadata = conformanceMetadata{}
	h.srv.deps.Watchlist = &fakeWatchlist{items: []models.WatchlistItem{
		{ID: "tmdb:movie:603", MediaType: "movie", Name: "The Matrix", Year: 1999, Overview: "A movie.", Genres: []string{"Drama", "Comedy"}, RuntimeMinutes: 136, ReleaseDate: "1999-03-31",
			ExternalIDs: map[string]string{"tmdb": "603", "imdb": "tt0133093"}, PosterURL: "https://image.tmdb.org/t/p/w500/matrix.jpg", BackdropURL: "https://image.tmdb.org/t/p/w1280/matrix.jpg"},
		{ID: "tmdb:tv:1399", MediaType: "series", Name: "Game of Thrones", Year: 2011, Overview: "A series.", Genres: []string{"Drama"}, ReleaseDate: "2011-04-17",
			ExternalIDs: map[string]string{"tmdb": "1399", "tvdb": "121361"}, PosterURL: "https://image.tmdb.org/t/p/w500/got.jpg", BackdropURL: "https://image.tmdb.org/t/p/w1280/got.jpg"},
	}}
	installFakePlayback(t, h)
	installConformanceMedia(h)
	ch := &confHarness{harness: h, vars: map[string]string{"username": "Living Room", "password": "alice-pass"}, tokens: map[string]string{}}
	for client := range confClients {
		rec := ch.send(http.MethodPost, "/Users/AuthenticateByName", client, "", []byte(`{"Username":"Living Room","Pw":"alice-pass"}`))
		ch.tokens[client] = decode[dto.AuthenticationResult](t, rec).AccessToken
	}
	tok := ch.tokens["web"]
	get := func(path string) *httptest.ResponseRecorder { return ch.send(http.MethodGet, path, "web", tok, nil) }

	ch.vars["user"] = decode[dto.UserDto](t, get("/Users/Me")).ID
	for _, v := range decode[dto.QueryResult[dto.BaseItemDto]](t, get("/UserViews")).Items {
		switch v.Name {
		case "My Movies":
			ch.vars["moviesView"] = v.ID
		case "My Shows":
			ch.vars["showsView"] = v.ID
		}
	}
	if movies := decode[dto.QueryResult[dto.BaseItemDto]](t, get("/Items?ParentId="+ch.vars["moviesView"])).Items; len(movies) > 0 {
		ch.vars["movie"] = movies[0].ID
	}
	if next := decode[dto.QueryResult[dto.BaseItemDto]](t, get("/Shows/NextUp")).Items; len(next) > 0 {
		ch.vars["series"] = next[0].SeriesID
	}
	if seasons := decode[dto.QueryResult[dto.BaseItemDto]](t, get("/Shows/"+ch.vars["series"]+"/Seasons")).Items; len(seasons) > 0 {
		ch.vars["season"] = seasons[0].ID
	}
	if eps := decode[dto.QueryResult[dto.BaseItemDto]](t, get("/Shows/"+ch.vars["series"]+"/Episodes?SeasonId="+ch.vars["season"])).Items; len(eps) >= 2 {
		ch.vars["episode1"], ch.vars["episode2"] = eps[0].ID, eps[1].ID
	}
	if movie := decode[dto.BaseItemDto](t, get("/Items/"+ch.vars["movie"])); len(movie.People) > 0 {
		ch.vars["person"] = movie.People[0].ID
	}
	for _, k := range []string{"user", "moviesView", "showsView", "movie", "series", "season", "episode1", "episode2", "person"} {
		if ch.vars[k] == "" {
			t.Fatalf("conformance harness: no %s (vars %v)", k, ch.vars)
		}
	}
	return ch
}

func (h *confHarness) fill(s string) string {
	for k, v := range h.vars {
		s = strings.ReplaceAll(s, "{"+k+"}", v)
	}
	return s
}

func (h *confHarness) send(method, path, client, token string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	auth := confClients[client]
	if token != "" {
		auth += `, Token="` + token + `"`
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// run replays one fixture and returns the differences.
func (h *confHarness) run(t *testing.T, dir string, fx confFixture, api *confAPI) []confIssue {
	t.Helper()
	var want any
	if len(fx.Response) > 0 {
		want = decodeConfJSON(t, fx.Response)
	}
	status, got := h.response(t, dir, fx)
	if status != fx.Status {
		return []confIssue{{path: "$", kind: "status", msg: fmt.Sprintf("status %d, Jellyfin answers %d", status, fx.Status)}}
	}
	c := &confComparer{api: api, seen: map[string]bool{}}
	if want != nil {
		c.compare("$", fx.Schema, []any{want}, []any{got})
	}
	// Properties the schema calls required but Jellyfin itself leaves out
	// are not held against the bridge.
	jf := &confComparer{api: api, seen: map[string]bool{}}
	jf.sdk("$", fx.Schema, want)
	excused := map[string]bool{}
	for _, is := range jf.issues {
		excused[is.path+" "+is.kind] = true
		t.Logf("Jellyfin itself: %s %s: %s", is.path, is.kind, is.msg)
	}
	c.sdk("$", fx.Schema, got)
	var out []confIssue
	for _, is := range c.issues {
		if (is.kind == "required" || is.kind == "enum") && excused[is.path+" "+is.kind] {
			continue
		}
		out = append(out, is)
	}
	return out
}

// response performs the fixture's request on the bridge.
func (h *confHarness) response(t *testing.T, dir string, fx confFixture) (int, any) {
	t.Helper()
	if fx.Method == "WEBSOCKET" {
		return h.socket(t, fx)
	}
	var body []byte
	switch {
	case fx.BodyFile != "":
		raw, err := os.ReadFile(filepath.Join(dir, "requests", fx.BodyFile))
		if err != nil {
			t.Fatal(err)
		}
		body = []byte(h.fill(string(raw)))
	case len(fx.Body) > 0 && string(fx.Body) != "null":
		body = []byte(h.fill(string(fx.Body)))
	}
	token := ""
	if fx.Auth {
		token = h.tokens[fx.Client]
	}
	rec := h.send(fx.Method, h.fill(fx.Path), fx.Client, token, body)
	var got any
	if raw := bytes.TrimSpace(rec.Body.Bytes()); len(raw) > 0 {
		if err := json.Unmarshal(raw, &got); err != nil {
			got = string(raw)
		}
	}
	if fx.Path == "/Users/AuthenticateByName" && rec.Code == http.StatusOK {
		h.tokens[fx.Client] = decode[dto.AuthenticationResult](t, rec).AccessToken
	}
	return rec.Code, got
}

// socket opens /socket like jellyfin-web and returns the first message, or
// the answer to a KeepAlive when the fixture sends one.
func (h *confHarness) socket(t *testing.T, fx confFixture) (int, any) {
	t.Helper()
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	path := "/socket?ApiKey=" + url.QueryEscape(h.tokens[fx.Client]) + "&deviceId=conformance-web-device"
	_, _ = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return resp.StatusCode, nil
	}
	next := func() any {
		for {
			op, payload, err := readFrame(br)
			if err != nil {
				t.Fatalf("socket: %v", err)
			}
			if op == 0x1 {
				var v any
				if err := json.Unmarshal(payload, &v); err != nil {
					t.Fatalf("socket message %q: %v", payload, err)
				}
				return v
			}
		}
	}
	first := next()
	if len(fx.Body) == 0 || string(fx.Body) == "null" {
		return resp.StatusCode, first
	}
	// Client frames are masked (RFC 6455); a zero mask keeps the payload as is.
	payload := bytes.TrimSpace(fx.Body)
	frame := append([]byte{0x81, 0x80 | byte(len(payload)), 0, 0, 0, 0}, payload...)
	if _, err := conn.Write(frame); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, next()
}

func decodeConfJSON(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// --- comparison ---------------------------------------------------------------

type confIssue struct {
	path string // "$.Items[].UserData.Played"
	kind string // status | missing | null | type | empty | value | required | enum
	msg  string
}

type confComparer struct {
	api    *confAPI
	issues []confIssue
	seen   map[string]bool
}

func (c *confComparer) add(path, kind, msg string) {
	if key := path + " " + kind; !c.seen[key] {
		c.seen[key] = true
		c.issues = append(c.issues, confIssue{path: path, kind: kind, msg: msg})
	}
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64, json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// confMapFields are objects keyed by data (image types, tags, providers),
// not by field names: only their values are compared.
var confMapFields = map[string]bool{"ImageTags": true, "ImageBlurHashes": true, "ProviderIds": true, "RequiredHttpHeaders": true, "CustomPrefs": true}

func isConfMap(path, kind string) bool {
	if strings.HasPrefix(kind, "{}") || strings.HasSuffix(path, "ImageBlurHashes.*") {
		return true
	}
	return confMapFields[path[strings.LastIndex(path, ".")+1:]]
}

// compare checks the bridge values bs at path against Jellyfin's values js
// (both without nulls). kind is the OpenAPI type of the values, if known.
func (c *confComparer) compare(path, kind string, js, bs []any) {
	if len(js) == 0 || len(bs) == 0 {
		return
	}
	want := jsonKind(js[0])
	var same []any
	for _, b := range bs {
		if got := jsonKind(b); got != want {
			c.add(path, "type", fmt.Sprintf("bridge sends %s, Jellyfin %s", got, want))
			continue
		}
		same = append(same, b)
	}
	switch want {
	case "object":
		if isConfMap(path, kind) {
			c.compare(path+".*", strings.TrimPrefix(kind, "{}"), mapValues(js), mapValues(same))
			return
		}
		c.compareObjects(path, kind, js, same)
	case "array":
		var je, be []any
		for _, j := range js {
			je = append(je, nonNull(j.([]any))...)
		}
		for _, b := range same {
			be = append(be, nonNull(b.([]any))...)
		}
		if len(je) == 0 {
			return
		}
		if len(be) == 0 {
			if len(same) > 0 {
				c.add(path, "empty", fmt.Sprintf("bridge sends [], Jellyfin %d element(s)", len(je)))
			}
			return
		}
		elemKind := strings.TrimPrefix(kind, "[]")
		jg, bg := groupByType(je), groupByType(be)
		common := false
		for typ, jItems := range jg {
			if bItems, ok := bg[typ]; ok && typ != "" {
				common = true
				c.compare(path+"[]", elemKind, jItems, bItems)
			}
		}
		if !common {
			if _, untyped := jg[""]; untyped || len(bg[""]) > 0 {
				c.compare(path+"[]", elemKind, je, be)
				return
			}
			// Different kinds of items (episodes vs series): their fields
			// cannot be compared, only the kinds are reported.
			c.add(path+"[].Type", "value", fmt.Sprintf("bridge sends %s, Jellyfin %s", typeNames(bg), typeNames(jg)))
		}
	}
}

func (c *confComparer) compareObjects(path, kind string, js, bs []any) {
	if len(bs) == 0 {
		return
	}
	// A field counts when Jellyfin sends it non-null in every sample.
	keys := map[string]int{}
	for _, j := range js {
		for k, v := range j.(map[string]any) {
			if v != nil {
				keys[k]++
			}
		}
	}
	names := make([]string, 0, len(keys))
	for k, n := range keys {
		if n == len(js) {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	var props map[string]string
	if s, ok := c.api.Schemas[kind]; ok {
		props = s.Props
	}
	for _, k := range names {
		p := path + "." + k
		var jv, bv []any
		for _, j := range js {
			jv = append(jv, j.(map[string]any)[k])
		}
		missing, nulls := 0, 0
		for _, b := range bs {
			v, ok := b.(map[string]any)[k]
			switch {
			case !ok:
				missing++
			case v == nil:
				nulls++
			default:
				bv = append(bv, v)
			}
		}
		of := ""
		if len(bs) > 1 {
			of = fmt.Sprintf(" (in %d of %d objects)", missing+nulls, len(bs))
		}
		if missing > 0 && allEmpty(jv) {
			// Kept apart from "missing": most clients treat an absent list
			// like an empty one, but not all (ImageTags in Android TV).
			c.add(p, "absent-empty", fmt.Sprintf("Jellyfin sends an empty %s, the bridge leaves it out%s", jsonKind(jv[0]), of))
		} else if missing > 0 {
			c.add(p, "missing", fmt.Sprintf("Jellyfin sends %s %s, the bridge leaves it out%s", jsonKind(jv[0]), preview(jv[0]), of))
		} else if nulls > 0 {
			c.add(p, "null", fmt.Sprintf("Jellyfin sends %s %s, the bridge null%s", jsonKind(jv[0]), preview(jv[0]), of))
		}
		if confValueKeys[k] {
			c.compareValues(p, jv, bv)
		}
		c.compare(p, props[k], jv, bv)
	}
}

// compareValues: when Jellyfin sends one value throughout, the bridge must too.
func (c *confComparer) compareValues(path string, js, bs []any) {
	if jsonKind(js[0]) == "object" || jsonKind(js[0]) == "array" {
		return
	}
	for _, j := range js[1:] {
		if j != js[0] {
			return
		}
	}
	for _, b := range bs {
		if b != js[0] {
			c.add(path, "value", fmt.Sprintf("bridge sends %v, Jellyfin %v", preview(b), preview(js[0])))
			return
		}
	}
}

// sdk checks v against the OpenAPI type kind: non-nullable properties must
// be there, enum values must be known.
func (c *confComparer) sdk(path, kind string, v any) {
	if v == nil || kind == "" {
		return
	}
	switch {
	case strings.HasPrefix(kind, "[]"):
		if arr, ok := v.([]any); ok {
			for _, e := range arr {
				c.sdk(path+"[]", kind[2:], e)
			}
		}
	case strings.HasPrefix(kind, "{}"):
		if m, ok := v.(map[string]any); ok {
			for _, e := range m {
				c.sdk(path+".*", kind[2:], e)
			}
		}
	case strings.HasPrefix(kind, "enum:"):
		name := strings.TrimPrefix(kind, "enum:")
		s, ok := v.(string)
		if !ok {
			return // a type difference, reported by compare when Jellyfin sends the field
		}
		for _, e := range c.api.Enums[name] {
			if e == s {
				return
			}
		}
		c.add(path, "enum", fmt.Sprintf("%q is not a %s value: the Kotlin SDK cannot decode it", s, name))
	default:
		schema, ok := c.api.Schemas[kind]
		obj, isObj := v.(map[string]any)
		if !ok || !isObj {
			return
		}
		for _, req := range schema.Required {
			if val, present := obj[req]; !present || val == nil {
				c.add(path+"."+req, "required", fmt.Sprintf("non-nullable in %s: the Kotlin SDK fails to decode the response without it", kind))
			}
		}
		keys := make([]string, 0, len(schema.Props))
		for k := range schema.Props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			c.sdk(path+"."+k, schema.Props[k], obj[k])
		}
	}
}

func mapValues(objs []any) []any {
	var out []any
	for _, o := range objs {
		m := o.(map[string]any)
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if m[k] != nil {
				out = append(out, m[k])
			}
		}
	}
	return out
}

// allEmpty reports whether every value is [] or {}.
func allEmpty(vs []any) bool {
	for _, v := range vs {
		switch t := v.(type) {
		case []any:
			if len(t) > 0 {
				return false
			}
		case map[string]any:
			if len(t) > 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func nonNull(in []any) []any {
	out := make([]any, 0, len(in))
	for _, v := range in {
		if v != nil {
			out = append(out, v)
		}
	}
	return out
}

// groupByType groups objects by their "Type" (item kinds, stream types,
// person kinds), which decides the fields they carry.
func groupByType(items []any) map[string][]any {
	out := map[string][]any{}
	for _, it := range items {
		typ := ""
		if m, ok := it.(map[string]any); ok {
			typ, _ = m["Type"].(string)
		}
		out[typ] = append(out[typ], it)
	}
	return out
}

func typeNames(groups map[string][]any) string {
	names := make([]string, 0, len(groups))
	for k := range groups {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func preview(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	raw := bytes.TrimSpace(buf.Bytes())
	if len(raw) > 40 {
		return string(raw[:37]) + "..."
	}
	return string(raw)
}

// TestConformanceComparer checks the comparison itself on small samples.
func TestConformanceComparer(t *testing.T) {
	api := &confAPI{Enums: map[string][]string{"Kind": {"Movie", "Episode"}}}
	api.Schemas = map[string]struct {
		Required []string          `json:"required"`
		Props    map[string]string `json:"props"`
	}{
		"Item":   {Required: []string{"Id", "Type"}, Props: map[string]string{"Type": "enum:Kind", "Streams": "[]Stream"}},
		"Stream": {Required: []string{"Index"}},
	}
	parse := func(s string) any {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	jellyfin := parse(`{"Id":"a","Type":"Movie","Name":"x","Year":1999,"Tags":[],"Gone":null,"IsFolder":false,
		"Streams":[{"Type":"Video","Index":0,"Width":1},{"Type":"Audio","Index":1,"Channels":2}],
		"ImageTags":{"Primary":"t"},"People":[{"Name":"p"}]}`)
	bridge := parse(`{"Id":"b","Type":"Film","Year":"1999","IsFolder":true,
		"Streams":[{"Type":"Video","Width":1},{"Type":"Audio","Index":1,"Channels":null}],
		"ImageTags":{"Thumb":"u"},"People":[],"Extra":1}`)
	c := &confComparer{api: api, seen: map[string]bool{}}
	c.compare("$", "Item", []any{jellyfin}, []any{bridge})
	c.sdk("$", "Item", bridge)
	got := map[string]bool{}
	for _, is := range c.issues {
		got[is.path+" "+is.kind] = true
	}
	want := []string{
		"$.Name missing", "$.Tags absent-empty", "$.Year type", "$.IsFolder value", "$.Type value",
		"$.Streams[].Index missing", "$.Streams[].Channels null", "$.People empty",
		"$.Type enum", "$.Streams[].Index required",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("not reported: %s", w)
		}
		delete(got, w)
	}
	// Null in Jellyfin, extra bridge fields and map keys (ImageTags) are no issues.
	for k := range got {
		t.Errorf("unexpected issue: %s", k)
	}
	for _, tc := range []struct {
		pattern, id string
		ok          bool
	}{
		{"* *.Path missing", "item_movie $.MediaSources[].Path missing", true},
		{"* *.Path missing", "item_movie $.ParentPath missing", false},
		{"items_filters $.Genres[] type", "items_filters $.Genres[] type", true},
		{"item_* *.Width missing", "items_movies $.Items[].Width missing", false},
		{"items_* *.Width missing", "items_movies $.Items[].Width missing", true},
	} {
		if globMatch(tc.pattern, tc.id) != tc.ok {
			t.Errorf("globMatch(%q, %q) != %v", tc.pattern, tc.id, tc.ok)
		}
	}
}
