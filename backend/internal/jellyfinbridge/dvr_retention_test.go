package jellyfinbridge

import (
	"encoding/json"
	"math"
	"net/http"
	"sync"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

func seriesTimerByID(t *testing.T, h *harness, tok, id string) timerInfo {
	t.Helper()
	return decode[timerInfo](t, h.do(http.MethodGet, "/LiveTv/SeriesTimers/"+id, tok, nil))
}

// A rule's keep shows as KeepUpTo / KeepUntil; jellyfin-web's editor posts
// KeepUpTo back (as a string) with every save, which changes the keep only
// when the value differs from the one reported.
func TestSeriesTimerKeepUpTo(t *testing.T) {
	h, f, tok := dvrHarness(t)
	f.rules = []models.RecordingRule{
		{ID: "2222222-0000-0000-0000-000000000001", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "News", ChannelID: "ch-1", Enabled: true,
			Keep: models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 3}},
		{ID: "2222222-0000-0000-0000-000000000002", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Film", ChannelID: "ch-1", Enabled: true,
			Keep: models.RecordingKeep{Mode: models.RecordingKeepDays, N: 7}},
	}
	latestID, daysID := compactID(f.rules[0].ID), compactID(f.rules[1].ID)

	latest := seriesTimerByID(t, h, tok, latestID)
	if latest.KeepUpTo == nil || *latest.KeepUpTo != 3 || latest.KeepUntil != "UntilDeleted" {
		t.Fatalf("latest rule: KeepUpTo=%v KeepUntil=%q", latest.KeepUpTo, latest.KeepUntil)
	}
	days := seriesTimerByID(t, h, tok, daysID)
	if days.KeepUpTo == nil || *days.KeepUpTo != 0 || days.KeepUntil != "UntilDate" {
		t.Fatalf("days rule: KeepUpTo=%v KeepUntil=%q", days.KeepUpTo, days.KeepUntil)
	}

	// Saving the editor unchanged leaves both alone.
	for _, timer := range []timerInfo{latest, days} {
		if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+timer.ID, tok, timer); rec.Code != http.StatusNoContent {
			t.Fatalf("round trip %s: %d %s", timer.Name, rec.Code, rec.Body.String())
		}
	}
	if f.keepUpdates != 0 || f.rules[1].Keep != (models.RecordingKeep{Mode: models.RecordingKeepDays, N: 7}) {
		t.Fatalf("round trip changed a keep: updates=%d rules=%+v", f.keepUpdates, f.rules)
	}

	// jellyfin-web sends the number as a string.
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+daysID, tok, map[string]any{"KeepUpTo": "4"}); rec.Code != http.StatusNoContent {
		t.Fatalf("string KeepUpTo: %d %s", rec.Code, rec.Body.String())
	}
	if f.rules[1].Keep != (models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 4}) {
		t.Fatalf("keep after KeepUpTo \"4\" = %+v", f.rules[1].Keep)
	}
	// 0 keeps everything.
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+latestID, tok, map[string]any{"KeepUpTo": 0}); rec.Code != http.StatusNoContent {
		t.Fatalf("KeepUpTo 0: %d", rec.Code)
	}
	if f.rules[0].Keep.Effective().Mode != models.RecordingKeepAll {
		t.Fatalf("keep after KeepUpTo 0 = %+v", f.rules[0].Keep)
	}
	// Too many is capped; null and junk are ignored rather than refused.
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+latestID, tok, map[string]any{"KeepUpTo": 5000}); rec.Code != http.StatusNoContent {
		t.Fatalf("KeepUpTo 5000: %d", rec.Code)
	}
	if f.rules[0].Keep != (models.RecordingKeep{Mode: models.RecordingKeepLatest, N: models.MaxRecordingKeepN}) {
		t.Fatalf("keep after KeepUpTo 5000 = %+v", f.rules[0].Keep)
	}
	updates := f.keepUpdates
	for _, junk := range []any{nil, "lots", true, map[string]any{}} {
		if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+latestID, tok, map[string]any{"KeepUpTo": junk, "PostPaddingSeconds": 60}); rec.Code != http.StatusNoContent {
			t.Fatalf("KeepUpTo %v: %d %s", junk, rec.Code, rec.Body.String())
		}
	}
	if f.keepUpdates != updates || f.rules[0].PaddingAfterSeconds != 60 {
		t.Fatalf("junk KeepUpTo changed the keep (%d updates) or dropped the edit: %+v", f.keepUpdates-updates, f.rules[0])
	}
}

func TestLenientInt(t *testing.T) {
	cases := map[string]struct {
		set   bool
		value int
	}{
		`3`: {true, 3}, `"7"`: {true, 7}, `" 2 "`: {true, 2}, `0`: {true, 0}, `-1`: {true, -1}, `2.0`: {true, 2},
		`null`: {}, `"x"`: {}, `""`: {}, `true`: {}, `[]`: {}, `1e300`: {},
	}
	for in, want := range cases {
		var got struct {
			N lenientInt `json:"n"`
		}
		if err := json.Unmarshal([]byte(`{"n":`+in+`}`), &got); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got.N.set != want.set || got.N.value != want.value {
			t.Errorf("%s: got %+v, want %+v", in, got.N, want)
		}
	}
	var absent timerRequest
	_ = json.Unmarshal([]byte(`{}`), &absent)
	if absent.KeepUpTo.set {
		t.Error("absent KeepUpTo is set")
	}
}

// A rule that follows the server's default keep reports the default's
// KeepUpTo / KeepUntil; saving the editor unchanged leaves it following the
// default, a different KeepUpTo gives it a keep of its own.
func TestSeriesTimerDefaultKeep(t *testing.T) {
	h, f, tok := dvrHarness(t)
	keepDefault := models.RecordingKeep{Mode: models.RecordingKeepDefault}
	f.defaultKeep = models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 5}
	f.rules = []models.RecordingRule{
		{ID: "2222222-0000-0000-0000-000000000003", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "News", ChannelID: "ch-1", Enabled: true,
			Keep: keepDefault},
		{ID: "2222222-0000-0000-0000-000000000004", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Film", ChannelID: "ch-1", Enabled: true,
			Keep: keepDefault},
	}
	newsID, filmID := compactID(f.rules[0].ID), compactID(f.rules[1].ID)
	news := seriesTimerByID(t, h, tok, newsID)
	if news.KeepUpTo == nil || *news.KeepUpTo != 5 || news.KeepUntil != "UntilDeleted" {
		t.Fatalf("default latest 5: KeepUpTo=%v KeepUntil=%q", news.KeepUpTo, news.KeepUntil)
	}
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+newsID, tok, news); rec.Code != http.StatusNoContent {
		t.Fatalf("round trip: %d %s", rec.Code, rec.Body.String())
	}
	if f.keepUpdates != 0 || f.rules[0].Keep != keepDefault {
		t.Fatalf("round trip changed the keep: updates=%d keep=%+v", f.keepUpdates, f.rules[0].Keep)
	}
	// Another number: the latest N of its own; 0: all of its own.
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+newsID, tok, map[string]any{"KeepUpTo": "3"}); rec.Code != http.StatusNoContent {
		t.Fatalf("KeepUpTo 3: %d", rec.Code)
	}
	if f.rules[0].Keep != (models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 3}) {
		t.Fatalf("keep after KeepUpTo 3 = %+v", f.rules[0].Keep)
	}
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+filmID, tok, map[string]any{"KeepUpTo": 0}); rec.Code != http.StatusNoContent {
		t.Fatalf("KeepUpTo 0: %d", rec.Code)
	}
	if f.rules[1].Keep != (models.RecordingKeep{Mode: models.RecordingKeepAll}) {
		t.Fatalf("keep after KeepUpTo 0 = %+v", f.rules[1].Keep)
	}

	// A default the client cannot express reads as such and stays.
	f.defaultKeep = models.RecordingKeep{Mode: models.RecordingKeepWatched}
	f.rules[0].Keep = keepDefault
	updates := f.keepUpdates
	news = seriesTimerByID(t, h, tok, newsID)
	if news.KeepUpTo == nil || *news.KeepUpTo != 0 || news.KeepUntil != "UntilWatched" {
		t.Fatalf("default until watched: KeepUpTo=%v KeepUntil=%q", news.KeepUpTo, news.KeepUntil)
	}
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+newsID, tok, news); rec.Code != http.StatusNoContent {
		t.Fatalf("round trip: %d", rec.Code)
	}
	if f.keepUpdates != updates || f.rules[0].Keep != keepDefault {
		t.Fatalf("round trip changed the default keep: %+v", f.rules[0].Keep)
	}

	// Timers of recordings report the keep that applies to them too.
	start := time.Now().Add(time.Hour).UTC()
	f.recs = []models.Recording{{ID: "aaaaaaaa-0000-0000-0000-000000000010", UserID: h.alice.ID, Status: models.RecordingStatusPending, ChannelID: "ch-1",
		ChannelName: "Channel One", Title: "Later", StartAt: start, EndAt: start.Add(time.Hour), Keep: keepDefault}}
	f.defaultKeep = models.RecordingKeep{Mode: models.RecordingKeepSpace}
	timers := decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/Timers", tok, nil))
	if len(timers.Items) != 1 || timers.Items[0].KeepUntil != "UntilSpaceNeeded" {
		t.Fatalf("timers = %+v", timers.Items)
	}
}

// Without an effective keep (an older response), "default" reads as all.
func TestKeepWithoutEffectiveKeep(t *testing.T) {
	keepDefault := models.RecordingKeep{Mode: models.RecordingKeepDefault}
	if got := ruleKeep(models.RecordingRule{Keep: keepDefault}); got.Mode != models.RecordingKeepAll {
		t.Errorf("rule keep = %+v", got)
	}
	if got := ruleKeep(models.RecordingRule{}); got.Mode != models.RecordingKeepAll {
		t.Errorf("rule without keep = %+v", got)
	}
	if got := recordingKeep(models.Recording{Keep: keepDefault}); got.Mode != models.RecordingKeepAll {
		t.Errorf("recording keep = %+v", got)
	}
	effective := models.RecordingKeep{Mode: models.RecordingKeepDays, N: 3}
	if got := ruleKeep(models.RecordingRule{Keep: keepDefault, EffectiveKeep: &effective}); got != effective {
		t.Errorf("rule effective keep = %+v", got)
	}
}

// A series timer created with KeepUpTo keeps the latest N; without, it
// follows the server's default keep.
func TestCreateSeriesTimerKeepUpTo(t *testing.T) {
	h, f, tok := dvrHarness(t)
	prog := firstProgram(t, h, tok)
	defaults := decode[map[string]any](t, h.do(http.MethodGet, "/LiveTv/Timers/Defaults?programId="+prog.ID, tok, nil))
	defaults["KeepUpTo"] = "5"
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers", tok, defaults); rec.Code != http.StatusNoContent {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	defaults["KeepUpTo"] = 0
	defaults["RecordAnyChannel"] = true
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers", tok, defaults); rec.Code != http.StatusNoContent {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if len(f.rules) != 2 || f.rules[0].Keep != (models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 5}) || f.rules[1].Keep.Mode != models.RecordingKeepDefault {
		t.Fatalf("rules = %+v", f.rules)
	}
}

// Recordings keep their own watched state: playback reported for one goes
// to RecordingPlayback, marking it played to RecordingWatched, and its
// Played user data reads the recording's watched time. Other profiles
// change nothing.
func TestRecordingWatchedState(t *testing.T) {
	h, f, tok := dvrHarness(t)
	start := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	end := start.Add(time.Hour)
	const recID = "aaaaaaaa-0000-0000-0000-000000000001"
	f.recs = []models.Recording{{ID: recID, UserID: h.alice.ID, Status: models.RecordingStatusCompleted, ChannelID: "ch-1", ChannelName: "Channel One",
		Title: "Old News", StartAt: start, EndAt: end, ActualStartAt: &start, ActualEndAt: &end, OutputPath: "/data/recordings/old.ts", OutputSizeBytes: 1000,
		Keep: models.RecordingKeep{Mode: models.RecordingKeepWatched}}}

	type playCall struct {
		profile, id       string
		position, percent float64
	}
	var mu sync.Mutex
	var plays []playCall
	var marks []bool
	h.srv.deps.RecordingPlayback = func(profileID, id string, position, percent float64) {
		mu.Lock()
		defer mu.Unlock()
		plays = append(plays, playCall{profileID, id, position, percent})
	}
	h.srv.deps.RecordingWatched = func(profileID, id string, watched bool) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		for i := range f.recs {
			if f.recs[i].ID == id && f.recs[i].UserID == profileID {
				marks = append(marks, watched)
				if watched {
					now := time.Now().UTC()
					f.recs[i].WatchedAt = &now
				} else {
					f.recs[i].WatchedAt = nil
				}
			}
		}
		return nil
	}

	list := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/LiveTv/Recordings", tok, nil))
	if len(list.Items) != 1 || list.Items[0].UserData == nil || list.Items[0].UserData.Played {
		t.Fatalf("recordings = %+v", list.Items)
	}
	id := list.Items[0].ID

	// 55 of 60 minutes: about 92 %.
	h.do(http.MethodPost, "/Sessions/Playing/Progress", tok, map[string]any{"ItemId": id, "PositionTicks": int64(3300) * ticksPerSecond})
	mu.Lock()
	got := append([]playCall(nil), plays...)
	mu.Unlock()
	if len(got) != 1 || got[0].profile != h.alice.ID || got[0].id != recID || got[0].position != 3300 || math.Abs(got[0].percent-91.67) > 0.1 {
		t.Fatalf("playback reports = %+v", got)
	}

	if rec := h.do(http.MethodPost, "/UserPlayedItems/"+id, tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("mark played: %d %s", rec.Code, rec.Body.String())
	}
	if len(marks) != 1 || !marks[0] {
		t.Fatalf("marks = %v", marks)
	}
	if item := decode[dto.BaseItemDto](t, h.do(http.MethodGet, "/Items/"+id, tok, nil)); item.UserData == nil || !item.UserData.Played {
		t.Fatalf("recording not played after marking: %+v", item.UserData)
	}
	if rec := h.do(http.MethodDelete, "/UserPlayedItems/"+id, tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("mark unplayed: %d", rec.Code)
	}
	if len(marks) != 2 || marks[1] || f.recs[0].WatchedAt != nil {
		t.Fatalf("marks = %v, watched = %v", marks, f.recs[0].WatchedAt)
	}

	// Bob neither reports playback of Alice's recording nor marks it.
	bob := h.login("Living Room", "bob-pass")
	h.do(http.MethodPost, "/Sessions/Playing/Progress", bob, map[string]any{"ItemId": id, "PositionTicks": int64(3500) * ticksPerSecond})
	h.do(http.MethodPost, "/UserPlayedItems/"+id, bob, nil)
	mu.Lock()
	defer mu.Unlock()
	if len(plays) != 1 || len(marks) != 2 {
		t.Fatalf("bob changed alice's recording: plays=%+v marks=%v", plays, marks)
	}
}

// A recording's timer says how long its file is kept.
func TestTimerKeepUntil(t *testing.T) {
	for keep, want := range map[models.RecordingKeepMode]string{
		"": "UntilDeleted", models.RecordingKeepAll: "UntilDeleted", models.RecordingKeepLatest: "UntilDeleted",
		models.RecordingKeepDays: "UntilDate", models.RecordingKeepWatched: "UntilWatched", models.RecordingKeepSpace: "UntilSpaceNeeded",
	} {
		if got := keepUntil(models.RecordingKeep{Mode: keep, N: 2}); got != want {
			t.Errorf("%q: %s, want %s", keep, got, want)
		}
	}
	h, f, tok := dvrHarness(t)
	start := time.Now().Add(time.Hour).UTC()
	f.recs = []models.Recording{{ID: "aaaaaaaa-0000-0000-0000-000000000009", UserID: h.alice.ID, Status: models.RecordingStatusPending, ChannelID: "ch-1",
		ChannelName: "Channel One", Title: "Later", StartAt: start, EndAt: start.Add(time.Hour), Keep: models.RecordingKeep{Mode: models.RecordingKeepSpace}}}
	timers := decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/Timers", tok, nil))
	if len(timers.Items) != 1 || timers.Items[0].KeepUntil != "UntilSpaceNeeded" {
		t.Fatalf("timers = %+v", timers.Items)
	}
}

// The timer defaults report the server's default keep, and a series timer
// created (or a paused rule resumed) with that KeepUpTo follows the
// default; another value is a keep of its own.
func TestNewSeriesTimerFollowsDefaultKeep(t *testing.T) {
	h, f, tok := dvrHarness(t)
	keepDefault := models.RecordingKeep{Mode: models.RecordingKeepDefault}
	f.defaultKeep = models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 4}
	prog := firstProgram(t, h, tok)
	defaults := decode[timerInfo](t, h.do(http.MethodGet, "/LiveTv/Timers/Defaults?programId="+prog.ID, tok, nil))
	if defaults.KeepUpTo == nil || *defaults.KeepUpTo != 4 || defaults.KeepUntil != "UntilDeleted" {
		t.Fatalf("defaults: KeepUpTo=%v KeepUntil=%q", defaults.KeepUpTo, defaults.KeepUntil)
	}
	create := func(keepUpTo any, anyChannel bool) models.RecordingRule {
		t.Helper()
		body := decode[map[string]any](t, h.do(http.MethodGet, "/LiveTv/Timers/Defaults?programId="+prog.ID, tok, nil))
		body["KeepUpTo"], body["RecordAnyChannel"] = keepUpTo, anyChannel
		if keepUpTo == nil {
			delete(body, "KeepUpTo")
		}
		f.rules = nil
		if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers", tok, body); rec.Code != http.StatusNoContent {
			t.Fatalf("create with KeepUpTo %v: %d %s", keepUpTo, rec.Code, rec.Body.String())
		}
		if len(f.rules) != 1 {
			t.Fatalf("rules = %+v", f.rules)
		}
		return f.rules[0]
	}
	for _, tc := range []struct {
		keepUpTo any
		want     models.RecordingKeep
	}{
		{4, keepDefault},
		{"4", keepDefault},
		{nil, keepDefault},
		{0, models.RecordingKeep{Mode: models.RecordingKeepAll}},
		{2, models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 2}},
	} {
		if rule := create(tc.keepUpTo, false); rule.Keep != tc.want {
			t.Errorf("KeepUpTo %v: keep %+v, want %+v", tc.keepUpTo, rule.Keep, tc.want)
		}
	}

	// A default the client cannot express reports 0 (and its KeepUntil);
	// 0 then follows it.
	f.defaultKeep = models.RecordingKeep{Mode: models.RecordingKeepDays, N: 7}
	defaults = decode[timerInfo](t, h.do(http.MethodGet, "/LiveTv/Timers/Defaults?programId="+prog.ID, tok, nil))
	if defaults.KeepUpTo == nil || *defaults.KeepUpTo != 0 || defaults.KeepUntil != "UntilDate" {
		t.Fatalf("days defaults: KeepUpTo=%v KeepUntil=%q", defaults.KeepUpTo, defaults.KeepUntil)
	}
	if rule := create(0, true); rule.Keep != keepDefault {
		t.Errorf("KeepUpTo 0 with a days default: %+v", rule.Keep)
	}

	// Resuming a paused rule: the defaults' KeepUpTo puts it on the
	// default, another value gives it that keep.
	f.defaultKeep = models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 4}
	paused := models.RecordingRule{ID: "5555555-0000-0000-0000-000000000009", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle,
		Pattern: "news at now", ChannelID: "ch-1", TvgID: "one", Enabled: false, Keep: models.RecordingKeep{Mode: models.RecordingKeepAll}}
	for _, tc := range []struct {
		keepUpTo int
		want     models.RecordingKeep
	}{
		{4, keepDefault},
		{0, models.RecordingKeep{Mode: models.RecordingKeepAll}},
		{6, models.RecordingKeep{Mode: models.RecordingKeepLatest, N: 6}},
	} {
		f.rules = []models.RecordingRule{paused}
		body := decode[map[string]any](t, h.do(http.MethodGet, "/LiveTv/Timers/Defaults?programId="+prog.ID, tok, nil))
		body["KeepUpTo"] = tc.keepUpTo
		if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers", tok, body); rec.Code != http.StatusNoContent {
			t.Fatalf("resume with KeepUpTo %d: %d %s", tc.keepUpTo, rec.Code, rec.Body.String())
		}
		if len(f.rules) != 1 || !f.rules[0].Enabled || f.rules[0].Keep != tc.want {
			t.Errorf("resume with KeepUpTo %d: rules %+v, want keep %+v", tc.keepUpTo, f.rules, tc.want)
		}
	}
}
