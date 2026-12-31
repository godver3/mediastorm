package jellyfinbridge

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// A failed read is an error, not "there is nothing any more".
func TestUnreadableRecordings(t *testing.T) {
	h, _, tok := dvrHarness(t)
	fail := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "database", http.StatusInternalServerError)
	}
	hs := &h.srv.deps.Handlers
	rules := hs.RecordingRules
	hs.RecordingRules = fail
	// A list fails only on what it is made from.
	for path, code := range map[string]int{"/LiveTv/Timers": 503, "/LiveTv/SeriesTimers": 503, "/LiveTv/Recordings": 200} {
		if rec := h.do(http.MethodGet, path, tok, nil); rec.Code != code {
			t.Errorf("rules unreadable, %s: %d", path, rec.Code)
		}
	}
	hs.RecordingRules, hs.RecordingsList = rules, fail
	for path, code := range map[string]int{"/LiveTv/Timers": 503, "/LiveTv/SeriesTimers": 200, "/LiveTv/Recordings": 503} {
		if rec := h.do(http.MethodGet, path, tok, nil); rec.Code != code {
			t.Errorf("recordings unreadable, %s: %d", path, rec.Code)
		}
	}
	// A server without recordings has none.
	hs.RecordingsList = nil
	for _, path := range []string{"/LiveTv/Timers", "/LiveTv/SeriesTimers", "/LiveTv/Recordings"} {
		if rec := h.do(http.MethodGet, path, tok, nil); rec.Code != http.StatusOK {
			t.Errorf("no recordings, %s: %d", path, rec.Code)
		}
	}
}

// A provider gave the channel a new ID: the guide ID still finds it, as in
// the recorder.
func TestTimerOnRenumberedChannel(t *testing.T) {
	h, f, tok := dvrHarness(t)
	prog := firstProgram(t, h, tok)
	f.recs = []models.Recording{{ID: "aaaaaaaa-0000-0000-0000-00000000000c", UserID: h.alice.ID, Status: models.RecordingStatusPending,
		ChannelID: "old-1", TvgID: "one", ChannelName: "Channel One", Title: prog.Name, StartAt: *prog.StartDate, EndAt: *prog.EndDate}}
	f.rules = []models.RecordingRule{{ID: "2222222-0000-0000-0000-000000000009", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle,
		Pattern: "Something else", ChannelID: "old-1", TvgID: "ONE", Enabled: true}}
	timers := decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/Timers", tok, nil))
	if len(timers.Items) != 1 || timers.Items[0].ChannelID != prog.ChannelID || timers.Items[0].ProgramID != prog.ID {
		t.Errorf("timer: %+v", timers.Items)
	}
	series := decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/SeriesTimers", tok, nil))
	if len(series.Items) != 1 || series.Items[0].ChannelID != prog.ChannelID {
		t.Errorf("series timer: %+v", series.Items)
	}
	if marked := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/LiveTv/Programs/"+prog.ID, tok, nil)); marked.TimerID != compactID(f.recs[0].ID) {
		t.Errorf("mark: %q", marked.TimerID)
	}
}

// A programme planned alone whose title also has a rule: Jellyfin names both,
// another bridge can ask for what really records it.
func TestTimersOwnRule(t *testing.T) {
	h, f, tok := dvrHarness(t)
	prog := firstProgram(t, h, tok)
	f.recs = []models.Recording{{ID: "aaaaaaaa-0000-0000-0000-00000000000d", UserID: h.alice.ID, Status: models.RecordingStatusPending,
		ChannelID: "ch-1", ChannelName: "Channel One", Title: prog.Name, StartAt: *prog.StartDate, EndAt: prog.StartDate.Add(time.Hour)}}
	f.rules = []models.RecordingRule{{ID: "2222222-0000-0000-0000-000000000008", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle,
		Pattern: prog.Name, ChannelID: "ch-1", Enabled: true}}
	rule := compactID(f.rules[0].ID)
	if marked := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/LiveTv/Programs/"+prog.ID, tok, nil)); marked.TimerID == "" || marked.SeriesTimerID != rule {
		t.Errorf("Jellyfin: %q %q", marked.TimerID, marked.SeriesTimerID)
	}
	ask := func() dto.BaseItemDto {
		rec := httptest.NewRecorder()
		h.srv.ServeAs(rec, httptest.NewRequest(http.MethodGet, "/items/"+prog.ID, nil), Caller{Profile: h.alice, TimersOwnRule: true})
		return decode[dto.BaseItemDto](t, rec)
	}
	if marked := ask(); marked.TimerID == "" || marked.SeriesTimerID != "" {
		t.Errorf("planned alone: %q %q", marked.TimerID, marked.SeriesTimerID)
	}
	f.recs[0].RuleID = f.rules[0].ID
	if marked := ask(); marked.SeriesTimerID != rule {
		t.Errorf("planned by the rule: %q", marked.SeriesTimerID)
	}
	f.recs = nil
	if marked := ask(); marked.SeriesTimerID != rule {
		t.Errorf("not planned yet: %q", marked.SeriesTimerID)
	}
}
