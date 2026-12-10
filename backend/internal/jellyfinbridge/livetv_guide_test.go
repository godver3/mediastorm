package jellyfinbridge

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// listEPG serves a fixed guide per tvg-id, like the EPG service: the
// programmes overlapping the requested window.
type listEPG map[string][]models.EPGProgram

func (e listEPG) GetScheduleMultiple(ids []string, start, end time.Time) map[string][]models.EPGProgram {
	out := map[string][]models.EPGProgram{}
	for _, id := range ids {
		for _, prog := range e[id] {
			if prog.Stop.After(start) && prog.Start.Before(end) {
				out[id] = append(out[id], prog)
			}
		}
	}
	return out
}

// guideHarness is a bridge with the given channels and guide.
func guideHarness(t *testing.T, channels []map[string]any, guide listEPG) (*harness, string) {
	t.Helper()
	h := newHarness(t, config.JellyfinBridgeSettings{})
	h.srv.deps.EPG = guide
	h.srv.deps.Handlers.LiveChannels = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"channels": channels})
	}
	liveChannelCache.mu.Lock()
	liveChannelCache.entries = map[string]channelCacheEntry{}
	liveChannelCache.mu.Unlock()
	return h, h.login("Living Room", "alice-pass")
}

func guideNames(items []dto.BaseItemDto) string {
	names := make([]string, len(items))
	for i, it := range items {
		names[i] = it.Name
	}
	return strings.Join(names, ",")
}

func TestChannelsAddCurrentProgramByDefaultAndNumbers(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h, tok := guideHarness(t, []map[string]any{
		{"id": "ch-1", "name": "One", "url": "http://tv.example/1.ts", "tvgId": "one", "number": "7"},
		{"id": "ch-2", "name": "Two", "url": "http://tv.example/2.ts", "tvgId": "two"},
	}, listEPG{"one": {{Title: "Now", Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)}}})

	// Without AddCurrentProgram Jellyfin adds it (jellyfin-web's channel cards).
	channels := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels", tok, nil))
	if len(channels.Items) != 2 || channels.Items[0].CurrentProgram == nil || channels.Items[0].CurrentProgram.Name != "Now" {
		t.Fatalf("channels = %+v", channels.Items)
	}
	// The source's number (tvg-chno), else the lineup position.
	if channels.Items[0].Number != "7" || channels.Items[0].ChannelNumber != "7" || channels.Items[1].Number != "2" {
		t.Fatalf("numbers = %q, %q", channels.Items[0].Number, channels.Items[1].Number)
	}
	if channels.Items[0].CurrentProgram.ChannelNumber != "7" {
		t.Fatalf("programme channel number = %q", channels.Items[0].CurrentProgram.ChannelNumber)
	}
	// The guide turns it off.
	channels = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?AddCurrentProgram=false&Limit=1&StartIndex=1", tok, nil))
	if channels.TotalRecordCount != 2 || channels.StartIndex != 1 || len(channels.Items) != 1 || channels.Items[0].Name != "Two" || channels.Items[0].CurrentProgram != nil {
		t.Fatalf("paged channels = %+v", channels)
	}
}

// The guide's category filter keeps the channels airing such a programme
// now or soon; several categories are alternatives.
func TestChannelsCategoryFilter(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h, tok := guideHarness(t, []map[string]any{
		{"id": "ch-1", "name": "Sport", "url": "http://tv.example/1.ts", "tvgId": "one"},
		{"id": "ch-2", "name": "News", "url": "http://tv.example/2.ts", "tvgId": "two"},
		{"id": "ch-3", "name": "Later sport", "url": "http://tv.example/3.ts", "tvgId": "three"},
		{"id": "ch-4", "name": "No guide", "url": "http://tv.example/4.ts"},
	}, listEPG{
		"one":   {{Title: "Match", Categories: []string{"Sports"}, Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)}},
		"two":   {{Title: "Headlines", Categories: []string{"News"}, Start: now.Add(30 * time.Minute), Stop: now.Add(time.Hour)}},
		"three": {{Title: "Match", Categories: []string{"Sports"}, Start: now.Add(5 * time.Hour), Stop: now.Add(6 * time.Hour)}},
	})
	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?IsSports=true", tok, nil))
	if guideNames(got.Items) != "Sport" || got.TotalRecordCount != 1 {
		t.Fatalf("sports channels = %s", guideNames(got.Items))
	}
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels?IsSports=true&IsNews=true", tok, nil))
	if guideNames(got.Items) != "Sport,News" {
		t.Fatalf("sports or news channels = %s", guideNames(got.Items))
	}
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Channels", tok, nil))
	if got.TotalRecordCount != 4 {
		t.Fatalf("unfiltered = %s", guideNames(got.Items))
	}
}

func TestProgrammeAiringFlags(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h, tok := guideHarness(t, []map[string]any{
		{"id": "ch-1", "name": "One", "url": "http://tv.example/1.ts", "tvgId": "one"},
	}, listEPG{"one": {
		{Title: "Rerun", Episode: "S1 E1", PreviouslyShown: true, Start: now, Stop: now.Add(time.Hour)},
		{Title: "Premiere", Episode: "S1 E2", New: true, Premiere: true, PreviouslyShown: true, Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
		{Title: "Final", Categories: []string{"Sports"}, New: true, NewTag: true, Live: true, PreviouslyShown: true, Start: now.Add(2 * time.Hour), Stop: now.Add(3 * time.Hour)},
	}})
	progs := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs", tok, nil))
	if len(progs.Items) != 3 {
		t.Fatalf("programmes = %s", guideNames(progs.Items))
	}
	flags := func(it dto.BaseItemDto) [3]bool { return [3]bool{*it.IsRepeat, *it.IsPremiere, *it.IsLive} }
	// A repeat is previously shown without <new/>, like Jellyfin's XMLTV
	// import: a premiere shown before counts as one too.
	want := [][3]bool{{true, false, false}, {true, true, false}, {false, false, true}}
	for i, it := range progs.Items {
		if it.IsRepeat == nil || it.IsPremiere == nil || it.IsLive == nil || flags(it) != want[i] {
			t.Fatalf("%s: repeat/premiere/live = %v %v %v", it.Name, it.IsRepeat, it.IsPremiere, it.IsLive)
		}
	}
}

func TestProgrammeQueryFilters(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h, tok := guideHarness(t, []map[string]any{
		{"id": "ch-1", "name": "One", "url": "http://tv.example/1.ts", "tvgId": "one"},
		{"id": "ch-2", "name": "Two", "url": "http://tv.example/2.ts", "tvgId": "two"},
	}, listEPG{
		"one": {
			{Title: "Long Ago", Categories: []string{"Documentary"}, Start: now.Add(-30 * time.Hour), Stop: now.Add(-29 * time.Hour)},
			{Title: "Earlier", Categories: []string{"Documentary"}, Start: now.Add(-2 * time.Hour), Stop: now.Add(-time.Hour)},
			{Title: "Zebra", Categories: []string{"Documentary"}, Start: now, Stop: now.Add(time.Hour)},
			{Title: "Quiz", Categories: []string{"Game Show"}, Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
			{Title: "Late Movie", Categories: []string{"Movie"}, Start: now.Add(50 * time.Hour), Stop: now.Add(52 * time.Hour)},
		},
		"two": {
			{Title: "Animals", Categories: []string{"Documentary"}, Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
		},
	})
	get := func(query string) dto.QueryResult[dto.BaseItemDto] {
		t.Helper()
		return decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs?"+query, tok, nil))
	}
	ts := func(d time.Duration) string { return url.QueryEscape(now.Add(d).UTC().Format(time.RFC3339)) }
	threeDays := "&MaxStartDate=" + ts(72*time.Hour)

	// Without dates the next day; an end reads further.
	if got := get("HasAired=false"); guideNames(got.Items) != "Zebra,Quiz,Animals" {
		t.Fatalf("upcoming = %s", guideNames(got.Items))
	}
	if got := get("HasAired=false" + threeDays); guideNames(got.Items) != "Zebra,Quiz,Animals,Late Movie" {
		t.Fatalf("upcoming three days = %s", guideNames(got.Items))
	}
	if got := get("MinStartDate=" + ts(30*time.Minute) + "&MaxEndDate=" + ts(3*time.Hour)); guideNames(got.Items) != "Quiz,Animals" {
		t.Fatalf("start/end bounds = %s", guideNames(got.Items))
	}
	if got := get("HasAired=false&Genres=game%20show|movie" + threeDays); guideNames(got.Items) != "Quiz,Late Movie" {
		t.Fatalf("genres = %s", guideNames(got.Items))
	}
	genreID := h.srv.genreID("Documentary")
	if got := get("HasAired=false&GenreIds=" + genreID); guideNames(got.Items) != "Zebra,Animals" {
		t.Fatalf("genre ids = %s", guideNames(got.Items))
	}
	if got := get("HasAired=false&GenreIds=" + deriveID("genre", "unknown")); len(got.Items) != 0 {
		t.Fatalf("unknown genre id = %s", guideNames(got.Items))
	}
	if got := get("HasAired=false&SortBy=SortName&Limit=2&StartIndex=1" + threeDays); guideNames(got.Items) != "Late Movie,Quiz" || got.TotalRecordCount != 4 || got.StartIndex != 1 {
		t.Fatalf("by name, paged = %s (%d)", guideNames(got.Items), got.TotalRecordCount)
	}
	if got := get("HasAired=false&SortBy=StartDate&SortOrder=Descending" + threeDays); guideNames(got.Items) != "Late Movie,Animals,Quiz,Zebra" {
		t.Fatalf("descending = %s", guideNames(got.Items))
	}
	// The past: back as far as the guide keeps, not only the last hour.
	if got := get("HasAired=true"); guideNames(got.Items) != "Long Ago,Earlier" {
		t.Fatalf("aired = %s", guideNames(got.Items))
	}
	if got := get("HasAired=true&MinEndDate=" + ts(-3*time.Hour)); guideNames(got.Items) != "Earlier" {
		t.Fatalf("aired since = %s", guideNames(got.Items))
	}
	if got := get("MaxStartDate=" + ts(-20*time.Hour)); guideNames(got.Items) != "Long Ago" {
		t.Fatalf("started before = %s", guideNames(got.Items))
	}

	// Date bounds are display times: with a guide correction of an hour the
	// programmes air an hour later.
	h.srv.deps.EPGTimeOffset = func(string) time.Duration { return time.Hour }
	got := get("MinStartDate=" + ts(30*time.Minute) + "&MaxEndDate=" + ts(3*time.Hour))
	if guideNames(got.Items) != "Zebra,Quiz,Animals" || !timeOf(got.Items[0].StartDate).Equal(now.Add(time.Hour)) {
		t.Fatalf("with a guide offset = %s (%v)", guideNames(got.Items), got.Items[0].StartDate)
	}
}

// A series timer's airings: its title on its channel; an unknown one has none.
func TestProgrammesOfSeriesTimer(t *testing.T) {
	h, f, tok := dvrHarness(t)
	now := time.Now().Truncate(time.Minute)
	h.srv.deps.EPG = listEPG{"one": {
		{Title: "Quiz", Start: now, Stop: now.Add(time.Hour)},
		{Title: "News", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
		{Title: "Quiz", Start: now.Add(24 * time.Hour), Stop: now.Add(25 * time.Hour)},
	}}
	f.rules = append(f.rules, models.RecordingRule{ID: "rule-quiz", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Quiz", ChannelID: "ch-1", Enabled: true, NewOnly: true})
	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs?SeriesTimerId="+compactID("rule-quiz"), tok, nil))
	if guideNames(got.Items) != "Quiz,Quiz" {
		t.Fatalf("series timer programmes = %s", guideNames(got.Items))
	}
	got = decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs?SeriesTimerId=0123456789abcdef", tok, nil))
	if len(got.Items) != 0 {
		t.Fatalf("unknown series timer = %s", guideNames(got.Items))
	}
}

// Only IsAiring=true is "on now"; Android TV's "Coming up" asks for
// IsAiring=false&HasAired=false and gets what starts next.
func TestRecommendedProgramsComingUp(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	h, tok := guideHarness(t, []map[string]any{
		{"id": "ch-1", "name": "One", "url": "http://tv.example/1.ts", "tvgId": "one"},
	}, listEPG{"one": {
		{Title: "On now", Start: now.Add(-time.Minute), Stop: now.Add(time.Hour)},
		{Title: "Next", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
		{Title: "After", Start: now.Add(2 * time.Hour), Stop: now.Add(3 * time.Hour)},
	}})
	onNow := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs/Recommended?IsAiring=true", tok, nil))
	if guideNames(onNow.Items) != "On now" {
		t.Fatalf("on now = %s", guideNames(onNow.Items))
	}
	upcoming := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Programs/Recommended?IsAiring=false&HasAired=false&Limit=1", tok, nil))
	if guideNames(upcoming.Items) != "Next" || upcoming.TotalRecordCount != 2 {
		t.Fatalf("coming up = %s (%d)", guideNames(upcoming.Items), upcoming.TotalRecordCount)
	}
}
