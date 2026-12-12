package jellyfinbridge

import (
	"net/http"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// finishedRecording is a completed recording of the given length.
func finishedRecording(profileID, id, title string, length time.Duration, guide *models.RecordingGuide) models.Recording {
	start := time.Now().Add(-48 * time.Hour).UTC()
	end := start.Add(length)
	return models.Recording{ID: id, UserID: profileID, Status: models.RecordingStatusCompleted, ChannelID: "ch-1", ChannelName: "Channel One",
		Title: title, StartAt: start, EndAt: end, ActualStartAt: &start, ActualEndAt: &end, OutputPath: "/data/recordings/" + id + ".ts", OutputSizeBytes: 1000, Guide: guide}
}

// Android TV's and jellyfin-web's recording rows ask by kind; a series
// timer's recordings and a status narrow them too.
func TestRecordingFilters(t *testing.T) {
	h, f, tok := dvrHarness(t)
	f.rules = []models.RecordingRule{{ID: "3333333-0000-0000-0000-000000000009", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Quiz", ChannelID: "ch-1", Enabled: true}}
	f.recs = []models.Recording{
		finishedRecording(h.alice.ID, "aaaaaaaa-0000-0000-0000-000000000101", "Film", 2*time.Hour, &models.RecordingGuide{Categories: []string{"Movie"}}),
		finishedRecording(h.alice.ID, "aaaaaaaa-0000-0000-0000-000000000102", "Quiz", 30*time.Minute, &models.RecordingGuide{Episode: "S2 E4", Categories: []string{"Game Show"}}),
		finishedRecording(h.alice.ID, "aaaaaaaa-0000-0000-0000-000000000103", "Match", 2*time.Hour, &models.RecordingGuide{Categories: []string{"Sports"}}),
		finishedRecording(h.alice.ID, "aaaaaaaa-0000-0000-0000-000000000104", "Headlines", 15*time.Minute, &models.RecordingGuide{Categories: []string{"News"}}),
	}
	f.recs[1].RuleID = f.rules[0].ID
	get := func(query string) string {
		t.Helper()
		got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Recordings?"+query, tok, nil))
		found := map[string]bool{}
		for _, it := range got.Items {
			ref, _ := h.srv.ids.get(it.ID)
			found[ref.Source] = true
		}
		names := ""
		for _, rec := range f.recs { // in a fixed order
			if found[rec.ID] {
				names += rec.Title + ","
			}
		}
		return names
	}
	for query, want := range map[string]string{
		"IsMovie=true":  "Film,",
		"IsSeries=true": "Quiz,",
		"IsSports=true": "Match,",
		"IsNews=true":   "Headlines,",
		"IsMovie=false": "Quiz,Match,Headlines,",
		"SeriesTimerId=" + compactID(f.rules[0].ID): "Quiz,",
		"SeriesTimerId=0123456789abcdef":            "",
		"Status=Completed":                          "Film,Quiz,Match,Headlines,",
		"Status=InProgress":                         "",
		"":                                          "Film,Quiz,Match,Headlines,",
	} {
		if got := get(query); got != want {
			t.Errorf("%q: recordings = %q, want %q", query, got, want)
		}
	}
}

// A recording played part way is offered for resuming, per profile; played
// to the end or barely started it is not.
func TestRecordingResumePosition(t *testing.T) {
	h, f, tok := dvrHarness(t)
	f.recs = []models.Recording{finishedRecording(h.alice.ID, "aaaaaaaa-0000-0000-0000-000000000201", "Film", 100*time.Minute, nil)}
	list := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Recordings", tok, nil))
	item := list.Items[0]
	info := decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item.ID+"/PlaybackInfo", tok, map[string]any{}))
	report := func(kind string, minutes float64) {
		t.Helper()
		body := map[string]any{"ItemId": item.ID, "PlaySessionId": info.PlaySessionID, "PositionTicks": secondsToTicks(minutes * 60)}
		if rec := h.do(http.MethodPost, "/Sessions/Playing"+kind, tok, body); rec.Code != http.StatusNoContent {
			t.Fatalf("report %s: %d", kind, rec.Code)
		}
	}
	resume := func() dto.UserItemData {
		t.Helper()
		got := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+item.ID, tok, nil))
		if got.UserData == nil {
			t.Fatal("no user data")
		}
		return *got.UserData
	}
	report("/Progress", 30)
	if data := resume(); data.PlaybackPositionTicks != secondsToTicks(30*60) || data.PlayedPercentage == nil || int(*data.PlayedPercentage) != 30 {
		t.Fatalf("resume after 30 min = %+v", data)
	}
	// Progress while playing is written at most once a minute; the stop
	// always counts.
	report("/Progress", 40)
	if data := resume(); data.PlaybackPositionTicks != secondsToTicks(30*60) {
		t.Fatalf("resume rewritten at once: %+v", data)
	}
	report("/Stopped", 45)
	if data := resume(); data.PlaybackPositionTicks != secondsToTicks(45*60) {
		t.Fatalf("resume after the stop = %+v", data)
	}
	// Played to the end: nothing to resume, also when the play session is
	// gone (the recording's own length counts).
	report("/Stopped", 98)
	if data := resume(); data.PlaybackPositionTicks != 0 || data.PlayedPercentage != nil {
		t.Fatalf("resume after the end = %+v", data)
	}
	info = decode[dto.PlaybackInfoResponse](t, h.do(http.MethodPost, "/Items/"+item.ID+"/PlaybackInfo", tok, map[string]any{}))
	report("/Progress", 50)
	if rec := h.do(http.MethodDelete, "/LiveTv/Recordings/"+item.ID, tok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", rec.Code)
	}
	if _, ok := h.srv.liveStateGet(h.alice.ID, liveStateRecording, "aaaaaaaa-0000-0000-0000-000000000201"); ok {
		t.Fatal("deleted recording keeps its position")
	}
}

// jellyfin-web's Live TV "Recordings" tab lists the recording folders.
func TestRecordingFolders(t *testing.T) {
	h, _, tok := dvrHarness(t)
	got := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Recordings/Folders", tok, nil))
	if len(got.Items) != 1 || got.Items[0].Name != "Recordings" || got.Items[0].CollectionType != dto.CollectionHomeVideos {
		t.Fatalf("folders = %+v", got.Items)
	}
	views := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/UserViews", tok, nil))
	found := false
	for _, v := range views.Items {
		found = found || v.ID == got.Items[0].ID
	}
	if !found {
		t.Fatal("the folder is not the Recordings library")
	}
	// Without recording there is none.
	plain := newHarness(t, config.JellyfinBridgeSettings{})
	ptok := plain.login("Living Room", "alice-pass")
	if got := decode[dto.QueryResult[dto.BaseItemDto]](t, plain.do(http.MethodGet, "/LiveTv/Recordings/Folders", ptok, nil)); len(got.Items) != 0 || got.Items == nil {
		t.Fatalf("folders without DVR = %+v", got)
	}
}
