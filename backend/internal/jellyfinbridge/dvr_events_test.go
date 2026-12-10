package jellyfinbridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// socketEvent is one message from the socket.
type socketEvent struct {
	MessageType string
	Data        json.RawMessage
}

// readEvents reads socket messages until one of each wanted type arrived,
// failing after a few seconds; it returns them by type.
func readEvents(t *testing.T, br *bufio.Reader, wanted ...string) map[string]json.RawMessage {
	t.Helper()
	got := map[string]json.RawMessage{}
	for len(got) < len(wanted) {
		_, payload, err := readFrame(br)
		if err != nil {
			t.Fatalf("waiting for %v (got %v): %v", wanted, keysOf(got), err)
		}
		var ev socketEvent
		if json.Unmarshal(payload, &ev) == nil && slices.Contains(wanted, ev.MessageType) {
			if _, dup := got[ev.MessageType]; dup {
				t.Fatalf("%s twice: %s", ev.MessageType, payload)
			}
			got[ev.MessageType] = ev.Data
		} else if ev.MessageType != "KeepAlive" && ev.MessageType != "ForceKeepAlive" {
			t.Fatalf("unexpected message %s while waiting for %v", payload, wanted)
		}
	}
	return got
}

func keysOf(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// waitDVRBaseline waits until the event loop has read the profile's
// recordings once: changes from then on are events.
func waitDVRBaseline(t *testing.T, h *harness, profileID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		e := &h.srv.livetv.events
		e.mu.Lock()
		w := e.watches[profileID]
		ready := w != nil && w.last != nil
		e.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no first read of the recordings")
}

type libraryChangeMsg struct {
	FoldersAddedTo, FoldersRemovedFrom, CollectionFolders []string
	ItemsAdded, ItemsRemoved, ItemsUpdated                []string
	IsEmpty                                               bool
}

// Timers, series timers and recordings that mediastorm schedules, starts,
// finishes and deletes on its own reach the profile's sockets.
func TestDVRSocketEvents(t *testing.T) {
	old := libraryEventInterval
	libraryEventInterval = 20 * time.Millisecond
	defer func() { libraryEventInterval = old }()
	h, f, tok := dvrHarness(t)
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	conn, br := openSocket(t, srv, tok)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	waitDVRBaseline(t, h, h.alice.ID)

	start := time.Now().Add(time.Hour).UTC()
	rec := models.Recording{ID: "cccccccc-0000-0000-0000-000000000001", UserID: h.alice.ID, Status: models.RecordingStatusPending,
		ChannelID: "ch-1", ChannelName: "Channel One", Title: "Later", StartAt: start, EndAt: start.Add(time.Hour)}
	f.mu.Lock()
	f.recs = append(f.recs, rec)
	f.mu.Unlock()
	var timer timerEvent
	_ = json.Unmarshal(readEvents(t, br, "TimerCreated")["TimerCreated"], &timer)
	if timer.ID != compactID(rec.ID) {
		t.Fatalf("timer created = %+v", timer)
	}

	// It starts: a recording to watch, still a timer.
	f.mu.Lock()
	f.recs[0].Status, f.recs[0].OutputPath, f.recs[0].ActualStartAt = models.RecordingStatusRunning, "/data/recordings/later.ts", &start
	f.mu.Unlock()
	var change libraryChangeMsg
	_ = json.Unmarshal(readEvents(t, br, "LibraryChanged")["LibraryChanged"], &change)
	itemID := deriveID(refRecording, rec.ID)
	if !slices.Equal(change.ItemsAdded, []string{itemID}) || len(change.FoldersAddedTo) != 1 || !slices.Equal(change.CollectionFolders, change.FoldersAddedTo) ||
		change.ItemsRemoved == nil || change.ItemsUpdated == nil || change.FoldersRemovedFrom == nil {
		t.Fatalf("recording started: %+v", change)
	}
	if ref, ok := h.srv.ids.get(itemID); !ok || ref.Kind != refRecording {
		t.Fatal("added item unknown")
	}

	// It finishes: no longer a timer, the recording changed.
	f.mu.Lock()
	f.recs[0].Status = models.RecordingStatusCompleted
	f.mu.Unlock()
	got := readEvents(t, br, "TimerCancelled", "LibraryChanged")
	_ = json.Unmarshal(got["TimerCancelled"], &timer)
	change = libraryChangeMsg{}
	_ = json.Unmarshal(got["LibraryChanged"], &change)
	if timer.ID != compactID(rec.ID) || !slices.Equal(change.ItemsUpdated, []string{itemID}) || len(change.ItemsAdded) != 0 {
		t.Fatalf("recording finished: %+v %+v", timer, change)
	}

	// Series timers come and go.
	f.mu.Lock()
	f.rules = append(f.rules, models.RecordingRule{ID: "3333333-0000-0000-0000-000000000077", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Later", ChannelID: "ch-1", Enabled: true})
	f.mu.Unlock()
	_ = json.Unmarshal(readEvents(t, br, "SeriesTimerCreated")["SeriesTimerCreated"], &timer)
	if timer.ID != compactID("3333333-0000-0000-0000-000000000077") {
		t.Fatalf("series timer created = %+v", timer)
	}
	// Cancelled through the bridge.
	if rec := h.do(http.MethodDelete, "/LiveTv/SeriesTimers/"+timer.ID, tok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel series timer: %d", rec.Code)
	}
	_ = json.Unmarshal(readEvents(t, br, "SeriesTimerCancelled")["SeriesTimerCancelled"], &timer)
	if timer.ID != compactID("3333333-0000-0000-0000-000000000077") {
		t.Fatalf("series timer cancelled = %+v", timer)
	}

	// Deleted: removed from the library.
	if rec := h.do(http.MethodDelete, "/LiveTv/Recordings/"+itemID, tok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete recording: %d", rec.Code)
	}
	change = libraryChangeMsg{}
	_ = json.Unmarshal(readEvents(t, br, "LibraryChanged")["LibraryChanged"], &change)
	if !slices.Equal(change.ItemsRemoved, []string{itemID}) || len(change.FoldersRemovedFrom) != 1 || len(change.FoldersAddedTo) != 0 {
		t.Fatalf("recording deleted: %+v", change)
	}
}

// The loop runs only while a socket is open and ends with the server.
func TestDVREventLoopStops(t *testing.T) {
	old := libraryEventInterval
	libraryEventInterval = 10 * time.Millisecond
	defer func() { libraryEventInterval = old }()
	h, _, tok := dvrHarness(t)
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	conn, _ := openSocket(t, srv, tok)
	waitDVRBaseline(t, h, h.alice.ID)
	conn.Close()
	running := func() bool {
		e := &h.srv.livetv.events
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.running
	}
	deadline := time.Now().Add(3 * time.Second)
	for running() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if running() {
		t.Fatal("loop still running without sockets")
	}
	_, _ = openSocket(t, srv, tok)
	waitDVRBaseline(t, h, h.alice.ID)
	if err := h.srv.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if running() {
		e := &h.srv.livetv.events
		select {
		case <-e.done:
		default:
			t.Fatal("loop not stopped by shutdown")
		}
	}
}

// Android TV's "Scheduled" and "Recording now" lists.
func TestTimersActiveAndScheduled(t *testing.T) {
	h, f, tok := dvrHarness(t)
	now := time.Now().UTC()
	f.recs = []models.Recording{
		{ID: "dddddddd-0000-0000-0000-000000000001", UserID: h.alice.ID, Status: models.RecordingStatusRunning, ChannelID: "ch-1", Title: "Now", StartAt: now.Add(-time.Minute), EndAt: now.Add(time.Hour)},
		{ID: "dddddddd-0000-0000-0000-000000000002", UserID: h.alice.ID, Status: models.RecordingStatusPending, ChannelID: "ch-1", Title: "Later", StartAt: now.Add(2 * time.Hour), EndAt: now.Add(3 * time.Hour)},
	}
	names := func(query string) string {
		t.Helper()
		got := decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/Timers?"+query, tok, nil))
		out := ""
		for _, timer := range got.Items {
			out += timer.Name + ","
		}
		return out
	}
	for query, want := range map[string]string{
		"":                  "Now,Later,",
		"IsActive=true":     "Now,",
		"IsActive=false":    "Later,",
		"IsScheduled=true":  "Later,",
		"IsScheduled=false": "Now,",
	} {
		if got := names(query); got != want {
			t.Errorf("%q: timers = %q, want %q", query, got, want)
		}
	}
}

// jellyfin-web's series editor posts the whole series timer back: what a
// recording rule can do is saved, what it cannot is refused.
func TestSeriesTimerEdits(t *testing.T) {
	h, f, tok := dvrHarness(t)
	f.rules = []models.RecordingRule{{ID: "3333333-0000-0000-0000-000000000005", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "News at Now", ChannelID: "ch-1", Enabled: true}}
	id := compactID(f.rules[0].ID)
	fetched := func() map[string]any {
		var out map[string]any
		_ = json.Unmarshal(h.do(http.MethodGet, "/LiveTv/SeriesTimers/"+id, tok, nil).Body.Bytes(), &out)
		return out
	}
	edit := fetched()
	edit["PostPaddingSeconds"] = 600
	edit["KeepUpTo"] = "0" // jellyfin-web sends it as a string
	if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+id, tok, edit); rec.Code != http.StatusNoContent {
		t.Fatalf("supported edit: %d %s", rec.Code, rec.Body.String())
	}
	if f.rules[0].PaddingAfterSeconds != 600 {
		t.Fatalf("padding not saved: %+v", f.rules[0])
	}
	for name, change := range map[string]func(map[string]any){
		"any channel":   func(m map[string]any) { m["RecordAnyChannel"] = true },
		"set time":      func(m map[string]any) { m["RecordAnyTime"] = false },
		"some days":     func(m map[string]any) { m["Days"] = []string{"Monday", "Friday"} },
		"skip episodes": func(m map[string]any) { m["SkipEpisodesInLibrary"] = true },
	} {
		edit := fetched()
		change(edit)
		edit["PostPaddingSeconds"] = 900
		if rec := h.do(http.MethodPost, "/LiveTv/SeriesTimers/"+id, tok, edit); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, rec.Code)
		}
		if f.rules[0].PaddingAfterSeconds != 600 {
			t.Fatalf("%s: rule changed: %+v", name, f.rules[0])
		}
	}
}

// Series timer cards show an upcoming airing's picture.
func TestSeriesTimerImage(t *testing.T) {
	h, f, tok := dvrHarness(t)
	now := time.Now().Truncate(time.Minute)
	h.srv.deps.EPG = listEPG{"one": {
		{Title: "Quiz", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
		{Title: "Quiz", Icon: "https://img.example/quiz.jpg", Start: now.Add(26 * time.Hour), Stop: now.Add(27 * time.Hour)},
		{Title: "Other", Icon: "https://img.example/other.jpg", Start: now.Add(2 * time.Hour), Stop: now.Add(3 * time.Hour)},
	}}
	f.rules = []models.RecordingRule{
		{ID: "3333333-0000-0000-0000-000000000006", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Quiz", ChannelID: "ch-1", Enabled: true},
		{ID: "3333333-0000-0000-0000-000000000007", UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Never", AllChannels: true, Enabled: true},
	}
	list := decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/SeriesTimers", tok, nil))
	if len(list.Items) != 2 {
		t.Fatalf("series timers = %+v", list.Items)
	}
	quiz := list.Items[0]
	if quiz.ParentPrimaryImageTag != imageTag("https://img.example/quiz.jpg") || quiz.ParentPrimaryImageItemID == "" {
		t.Fatalf("series timer picture = %q %q", quiz.ParentPrimaryImageItemID, quiz.ParentPrimaryImageTag)
	}
	if ref, ok := h.srv.ids.get(quiz.ParentPrimaryImageItemID); !ok || ref.Kind != refProgram || ref.Ctx.Poster != "https://img.example/quiz.jpg" {
		t.Fatalf("picture item = %+v", ref)
	}
	if list.Items[1].ParentPrimaryImageItemID != "" {
		t.Fatalf("a series without airings has a picture: %+v", list.Items[1])
	}
	one := decode[timerInfo](t, h.do(http.MethodGet, "/LiveTv/SeriesTimers/"+quiz.ID, tok, nil))
	if one.ParentPrimaryImageItemID != quiz.ParentPrimaryImageItemID {
		t.Fatalf("single series timer picture = %q", one.ParentPrimaryImageItemID)
	}
	// The pictures are remembered: listing again reads no guide, and only a
	// changed timer is looked up again.
	reads := &countingEPG{EPGService: h.srv.deps.EPG}
	h.srv.deps.EPG = reads
	again := decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/SeriesTimers", tok, nil))
	if reads.n != 0 || again.Items[0].ParentPrimaryImageTag != quiz.ParentPrimaryImageTag {
		t.Fatalf("listed again: %d guide reads, %+v", reads.n, again.Items[0])
	}
	f.rules[0].Pattern = "Other"
	again = decode[dto.QueryResult[timerInfo]](t, h.do(http.MethodGet, "/LiveTv/SeriesTimers", tok, nil))
	if reads.n != 1 || again.Items[0].ParentPrimaryImageTag != imageTag("https://img.example/other.jpg") {
		t.Fatalf("changed timer: %d guide reads, %+v", reads.n, again.Items[0])
	}
}

// countingEPG counts the guide reads.
type countingEPG struct {
	EPGService
	n int
}

func (e *countingEPG) GetScheduleMultiple(ids []string, start, end time.Time) map[string][]models.EPGProgram {
	e.n++
	return e.EPGService.GetScheduleMultiple(ids, start, end)
}

// A timer made through the bridge reaches the other devices at once, with
// its programme (jellyfin-web's guide marks it).
func TestDVREventsAfterBridgeChange(t *testing.T) {
	old := libraryEventInterval
	libraryEventInterval = time.Hour
	defer func() { libraryEventInterval = old }()
	h, _, tok := dvrHarness(t)
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	conn, br := openSocket(t, srv, tok)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	waitDVRBaseline(t, h, h.alice.ID)
	prog := firstProgram(t, h, tok)
	defaults := decode[timerInfo](t, h.do(http.MethodGet, "/LiveTv/Timers/Defaults?programId="+prog.ID, tok, nil))
	if rec := h.do(http.MethodPost, "/LiveTv/Timers", tok, defaults); rec.Code != http.StatusNoContent {
		t.Fatalf("create timer: %d", rec.Code)
	}
	var timer timerEvent
	_ = json.Unmarshal(readEvents(t, br, "TimerCreated")["TimerCreated"], &timer)
	if timer.ID == "" || timer.ProgramID != prog.ID {
		t.Fatalf("timer created = %+v, programme %s", timer, prog.ID)
	}
}

// lockedWatchlist is a watchlist safe to change while the event loop reads it.
type lockedWatchlist struct {
	mu    sync.Mutex
	items []models.WatchlistItem
}

func (w *lockedWatchlist) List(string) ([]models.WatchlistItem, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.items), nil
}

func (w *lockedWatchlist) AddOrUpdate(_ string, in models.WatchlistUpsert) (models.WatchlistItem, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	item := models.WatchlistItem{ID: in.ID, MediaType: in.MediaType, Name: in.Name, ExternalIDs: in.ExternalIDs}
	w.items = append(w.items, item)
	return item, nil
}

func (w *lockedWatchlist) Remove(_, mediaType, id string) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, it := range w.items {
		if it.MediaType == mediaType && it.ID == id {
			w.items = slices.Delete(w.items, i, i+1)
			return true, nil
		}
	}
	return false, nil
}

// Titles added to or removed from the watchlist in mediastorm's own apps
// reach the sockets as library changes of "My Movies" / "My Shows".
func TestWatchlistLibraryEvents(t *testing.T) {
	old := libraryEventInterval
	libraryEventInterval = 20 * time.Millisecond
	defer func() { libraryEventInterval = old }()
	h := newHarness(t, config.JellyfinBridgeSettings{})
	list := &lockedWatchlist{items: []models.WatchlistItem{{ID: "tmdb:movie:603", MediaType: "movie", Name: "The Matrix", ExternalIDs: map[string]string{"tmdb": "603"}}}}
	h.srv.deps.Watchlist = list
	tok := h.login("Living Room", "alice-pass")
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	conn, br := openSocket(t, srv, tok)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	waitDVRBaseline(t, h, h.alice.ID)
	views := decode[dto.QueryResult[dto.BaseItemDto]](t, h.do(http.MethodGet, "/UserViews", tok, nil))
	folder := map[string]string{}
	for _, v := range views.Items {
		folder[v.Name] = v.ID
	}

	show := models.WatchlistItem{ID: "tmdb:tv:1399", MediaType: "series", Name: "Game of Thrones", ExternalIDs: map[string]string{"tmdb": "1399"}}
	list.mu.Lock()
	list.items = append(list.items, show)
	list.mu.Unlock()
	var change libraryChangeMsg
	_ = json.Unmarshal(readEvents(t, br, "LibraryChanged")["LibraryChanged"], &change)
	t2 := titleFromWatchlist(show)
	showID := deriveID(t2.refKind(), t2.source())
	if !slices.Equal(change.ItemsAdded, []string{showID}) || !slices.Equal(change.FoldersAddedTo, []string{folder["My Shows"]}) || len(change.ItemsRemoved) != 0 {
		t.Fatalf("title added: %+v (views %v)", change, folder)
	}
	if ref, ok := h.srv.ids.get(showID); !ok || ref.Kind != refSeries {
		t.Fatalf("added title unknown: %+v", ref)
	}

	list.mu.Lock()
	list.items = list.items[1:]
	list.mu.Unlock()
	change = libraryChangeMsg{}
	_ = json.Unmarshal(readEvents(t, br, "LibraryChanged")["LibraryChanged"], &change)
	matrix := titleFromWatchlist(models.WatchlistItem{ID: "tmdb:movie:603", MediaType: "movie", ExternalIDs: map[string]string{"tmdb": "603"}})
	if !slices.Equal(change.ItemsRemoved, []string{deriveID(matrix.refKind(), matrix.source())}) || !slices.Equal(change.FoldersRemovedFrom, []string{folder["My Movies"]}) {
		t.Fatalf("title removed: %+v", change)
	}
}

// A series recording schedules many airings at once, more than a socket's
// queue holds: every event arrives, the series timer first.
func TestDVREventBurstDelivered(t *testing.T) {
	old := libraryEventInterval
	libraryEventInterval = 20 * time.Millisecond
	defer func() { libraryEventInterval = old }()
	h, f, tok := dvrHarness(t)
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	conn, br := openSocket(t, srv, tok)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	waitDVRBaseline(t, h, h.alice.ID)
	const airings = 60
	ruleID := "3333333-0000-0000-0000-000000000088"
	f.mu.Lock()
	for i := 0; i < airings; i++ {
		start := time.Now().Add(time.Duration(i+1) * time.Hour).UTC()
		f.recs = append(f.recs, models.Recording{ID: fmt.Sprintf("eeeeeeee-0000-0000-0000-%012d", i), UserID: h.alice.ID, Status: models.RecordingStatusPending,
			ChannelID: "ch-1", ChannelName: "Channel One", Title: "Later", StartAt: start, EndAt: start.Add(time.Hour), RuleID: ruleID})
	}
	f.rules = append(f.rules, models.RecordingRule{ID: ruleID, UserID: h.alice.ID, MatchType: models.RecordingRuleMatchTitle, Pattern: "Later", ChannelID: "ch-1", Enabled: true})
	f.mu.Unlock()
	var order []string
	for len(order) < airings+1 {
		_, payload, err := readFrame(br)
		if err != nil {
			t.Fatalf("after %d events: %v", len(order), err)
		}
		var ev socketEvent
		_ = json.Unmarshal(payload, &ev)
		order = append(order, ev.MessageType)
	}
	if order[0] != "SeriesTimerCreated" {
		t.Fatalf("first event = %s", order[0])
	}
	for _, typ := range order[1:] {
		if typ != "TimerCreated" {
			t.Fatalf("events = %v", order)
		}
	}
}

// loginFromDevice signs in from a device of its own, so the session sits
// beside the harness's sign-in even where a new sign-in from the same
// device replaces the old one.
func loginFromDevice(h *harness, deviceID, username, password string) string {
	h.t.Helper()
	raw, _ := json.Marshal(map[string]string{"Username": username, "Pw": password})
	req := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", bytes.NewReader(raw))
	req.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Android TV", Device="Shield", Version="0.19.4", DeviceId="`+deviceID+`"`)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("login %q on %q: status %d: %s", username, deviceID, rec.Code, rec.Body.String())
	}
	return decode[dto.AuthenticationResult](h.t, rec).AccessToken
}

// Events are read as the newest socket still open: a closed socket's
// sign-in is not kept.
func TestLibraryEventsReadAsAnOpenSocket(t *testing.T) {
	h, _, first := dvrHarness(t)
	second := loginFromDevice(h, "second-device", "Living Room", "alice-pass")
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	openSocket(t, srv, first)
	waitDVRBaseline(t, h, h.alice.ID)
	conn, _ := openSocket(t, srv, second)
	reader := func() string {
		e := &h.srv.livetv.events
		e.mu.Lock()
		defer e.mu.Unlock()
		if w := e.watches[h.alice.ID]; w != nil && len(w.sockets) > 0 {
			return w.principal().Session.Token
		}
		return ""
	}
	deadline := time.Now().Add(3 * time.Second)
	for reader() != second && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reader() != second {
		t.Fatal("not read as the newest socket")
	}
	conn.Close()
	for reader() != first && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reader() != first {
		t.Fatal("still read as the closed socket")
	}
}

// Shutdown cuts a slow read short instead of waiting for it.
func TestShutdownCutsSlowLibraryReads(t *testing.T) {
	h, _, tok := dvrHarness(t)
	reading := make(chan struct{}, 1)
	h.srv.deps.Handlers.RecordingsList = func(w http.ResponseWriter, r *http.Request) {
		select {
		case reading <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}
	srv := httptest.NewServer(h.handler)
	defer srv.Close()
	openSocket(t, srv, tok)
	select {
	case <-reading:
	case <-time.After(3 * time.Second):
		t.Fatal("no read started")
	}
	start := time.Now()
	if err := h.srv.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("shutdown waited %v for the read", took)
	}
}
