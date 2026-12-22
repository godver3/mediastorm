package plexbridge

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

const (
	secondGUID = "c0000000000000000000000000000002"
	showNow    = "a0000000000000000000000000000001"
	showLater  = "a0000000000000000000000000000002"
	filmLater  = "a0000000000000000000000000000003"
	showOver   = "a0000000000000000000000000000004"
	filmOver   = "a0000000000000000000000000000005"
	viewGUID   = "d0000000000000000000000000000001"
)

// recorder is the core with its timers and series timers, as
// jellyfinbridge/dvr*.go answers. Profile p2 is a child, who may not record.
type recorder struct {
	*testCore
	mu      sync.Mutex
	guide   []dto.BaseItemDto
	timers  map[string][]map[string]any // by profile
	series  map[string][]map[string]any
	asked   []map[string]any
	n       int
	keep    int    // KeepUpTo of the server's default
	broken  bool   // the recordings cannot be read
	instead func() // what making a series timer does instead
}

func (c *recorder) ServeAs(w http.ResponseWriter, r *http.Request, caller jellyfinbridge.Caller) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, child := caller.Profile.ID, caller.Profile.ID == "p2"
	send := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	list, isSeries := c.timers, strings.HasPrefix(r.URL.Path, "/livetv/seriestimers")
	if isSeries {
		list = c.series
	}
	path := strings.TrimPrefix(strings.Replace(r.URL.Path, "/seriestimers", "/timers", 1), "/livetv/timers")
	switch {
	case r.URL.Path == "/users/me":
		send(dto.UserDto{Policy: &dto.UserPolicy{EnableLiveTvManagement: !child}})
	case strings.HasPrefix(r.URL.Path, "/items/a0"):
		for _, it := range c.guide {
			if it.ID == r.URL.Path[len("/items/"):] {
				send(c.marked(p, it, caller.TimersOwnRule))
				return
			}
		}
		http.NotFound(w, r)
	case r.URL.Path == "/livetv/programs":
		var items []dto.BaseItemDto
		for _, it := range c.guide {
			items = append(items, c.marked(p, it, caller.TimersOwnRule))
		}
		send(dto.QueryResult[dto.BaseItemDto]{Items: items})
	case r.URL.Path == "/items": // a list has no timers
		var items []dto.BaseItemDto
		for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
			for _, it := range c.guide {
				if it.ID == id {
					items = append(items, it)
				}
			}
		}
		send(dto.QueryResult[dto.BaseItemDto]{Items: items})
	case !strings.HasPrefix(r.URL.Path, "/livetv/timers") && !isSeries:
		c.testCore.ServeAs(w, r, caller)
	case path == "/defaults":
		send(map[string]any{"PrePaddingSeconds": 90, "PostPaddingSeconds": 300, "KeepUpTo": c.keep, "KeepUntil": "UntilDeleted", "RecordAnyChannel": false,
			"RecordNewOnly": false, "ChannelId": channelGUID, "ChannelName": "Eins: HD|1"})
	case path == "" && r.Method == http.MethodGet && c.broken:
		http.Error(w, "database", http.StatusServiceUnavailable)
	case path == "" && r.Method == http.MethodGet:
		items := []map[string]any{}
		if !child {
			items = append(items, list[p]...)
		}
		send(map[string]any{"Items": items})
	case path == "":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		c.asked = append(c.asked, in)
		if isSeries && c.instead != nil {
			c.instead()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		for _, it := range c.guide {
			if it.ID == in["ProgramId"] {
				list[p] = append(list[p], c.booked(it, in, isSeries))
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		i := slices.IndexFunc(list[p], func(t map[string]any) bool { return t["Id"] == path[1:] })
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodDelete {
			list[p] = slices.Delete(list[p], i, i+1)
		} else {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			c.asked = append(c.asked, in)
			if before, ok := in["PrePaddingSeconds"].(float64); ok && list[p][i]["Status"] == "InProgress" && before != asFloat(list[p][i]["PrePaddingSeconds"]) {
				http.Error(w, "started", http.StatusConflict)
				return
			}
			for k, v := range in {
				list[p][i][k] = v
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func asFloat(v any) float64 {
	switch v := v.(type) {
	case int:
		return float64(v)
	case float64:
		return v
	}
	return -1
}

func (c *recorder) booked(it dto.BaseItemDto, in map[string]any, series bool) map[string]any {
	c.n++
	t := map[string]any{"Id": fmt.Sprintf("b%031d", c.n), "Name": it.Name, "ChannelId": it.ChannelID, "ChannelName": it.ChannelName, "KeepUntil": "UntilDeleted"}
	if !series {
		status := "New"
		if !it.StartDate.After(time.Now()) {
			status = "InProgress"
		}
		t["Status"], t["ProgramId"], t["StartDate"], t["EndDate"], t["ProgramInfo"] = status, it.ID, it.StartDate, it.EndDate, it
	}
	for k, v := range in {
		t[k] = v
	}
	if t["RecordAnyChannel"] == true {
		delete(t, "ChannelId")
	}
	return t
}

// marked is a programme with its timer and series timer.
func (c *recorder) marked(profile string, it dto.BaseItemDto, own bool) dto.BaseItemDto {
	for _, t := range c.timers[profile] {
		if t["ProgramId"] == it.ID {
			it.TimerID = t["Id"].(string)
			it.SeriesTimerID, _ = t["SeriesTimerId"].(string)
		}
	}
	for _, t := range c.series[profile] {
		if t["Name"] == it.Name && t["RecordNewOnly"] != true && (it.TimerID == "" || !own) {
			it.SeriesTimerID = t["Id"].(string)
		}
	}
	return it
}

func newRecorder(t *testing.T) (*testServer, *recorder) {
	s := newTestServer(t)
	now := time.Now().Truncate(time.Second)
	yes, no := true, false
	programme := func(id, name, episode string, movie *bool, channel string, begin, length time.Duration) dto.BaseItemDto {
		from, to := now.Add(begin), now.Add(begin+length)
		ticks := int64(length / 100)
		return dto.BaseItemDto{ID: id, Type: dto.KindProgram, Name: name, EpisodeTitle: episode, IsMovie: movie, ChannelID: channel, ChannelName: "Eins", StartDate: &from, EndDate: &to, RunTimeTicks: &ticks}
	}
	c := &recorder{testCore: s.core, timers: map[string][]map[string]any{}, series: map[string][]map[string]any{}, guide: []dto.BaseItemDto{
		programme(showNow, "Show", "Now", &no, channelGUID, -time.Hour, 2*time.Hour),
		programme(showLater, "Show", "Later & more", &no, channelGUID, 3*time.Hour, time.Hour),
		programme(filmLater, "Film", "", &yes, channelGUID, 5*time.Hour, 2*time.Hour),
		programme(showOver, "Old", "Gone", nil, channelGUID, -3*time.Hour, time.Hour),
		programme(filmOver, "Old film", "", &yes, channelGUID, -5*time.Hour, time.Hour),
	}}
	s.core.answer("GET /userviews", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{
		{ID: viewGUID, Name: "Recordings", CollectionType: dto.CollectionHomeVideos}, {ID: "d0000000000000000000000000000002", Name: "Live TV", CollectionType: dto.CollectionLiveTV}}})
	s.deps.Core = c
	return s, c
}

func (s *testServer) templates(id string) []*answer {
	s.t.Helper()
	a := s.tree("GET", "/media/subscriptions/template?guid="+url.QueryEscape("local://"+text(s.ids.brief(id))))
	if t := a.child("SubscriptionTemplate"); t != nil {
		return t.list("MediaSubscription")
	}
	return nil
}

// path is what an app asks to save a template: its parameters as they are,
// and every setting, changed or not.
func (s *testServer) save(tpl *answer, change ...string) string {
	q := url.Values{"type": {tpl.str("type")}, "targetLibrarySectionID": {tpl.str("targetLibrarySectionID")}, "includeGrabs": {"1"}}
	for _, o := range tpl.list("Setting") {
		q.Set("prefs["+o.str("id")+"]", o.str("value"))
	}
	for i := 0; i < len(change); i += 2 {
		q.Set("prefs["+change[i]+"]", change[i+1])
	}
	return "/media/subscriptions?" + tpl.str("parameters") + "&" + q.Encode()
}

func option(a *answer, id string) *answer {
	for _, o := range a.list("Setting") {
		if o.str("id") == id {
			return o
		}
	}
	return &answer{}
}

func TestRecordOneProgramme(t *testing.T) {
	s, c := newRecorder(t)
	offered := s.templates(showLater)
	if len(offered) != 2 {
		t.Fatalf("%d templates", len(offered))
	}
	one := offered[0]
	if one.str("type") != "4" || one.str("title") != "This Episode" || one.str("selected") != "true" || one.str("targetLibrarySectionID") != text(s.ids.num(viewGUID)) ||
		one.child("Video").str("title") != "Later & more" || one.child("Video").str("grandparentTitle") != "Show" || one.str("airingsType") != "" {
		t.Errorf("template: %v", one.attrs)
	}
	var ids []string
	for _, o := range one.list("Setting") {
		ids = append(ids, o.str("id"))
	}
	if !slices.Equal(ids, []string{"startOffsetMinutes", "endOffsetMinutes", "oneShot"}) || option(one, "startOffsetMinutes").str("value") != "2" || option(one, "oneShot").str("hidden") != "true" {
		t.Errorf("settings of one programme: %v", ids)
	}

	made := s.tree("POST", s.save(one, "endOffsetMinutes", "10")).child("MediaSubscription")
	// 90 seconds are shown as 2 minutes and stay 90 seconds.
	if got := c.asked[0]; got["ProgramId"] != showLater || got["PrePaddingSeconds"] != 90.0 || got["PostPaddingSeconds"] != 600.0 || got["RecordAnyChannel"] != nil {
		t.Errorf("asked for %v", got)
	}
	key := made.str("key")
	grab := made.child("MediaGrabOperation")
	if key == "" || made.str("title") != "Show - Later & more" || option(made, "endOffsetMinutes").str("value") != "10" || option(made, "endOffsetMinutes").str("default") != "5" ||
		grab == nil || grab.str("mediaSubscriptionID") != key || grab.str("status") != "scheduled" {
		t.Fatalf("made: %v", made.attrs)
	}
	if programme := grab.child("Metadata"); programme.str("title") != "Later & more" || programme.str("subscriptionID") != key || programme.child("Media").str("beginsAt") == "" {
		t.Errorf("what is recorded: %v", programme.attrs)
	}

	if l := s.tree("GET", "/media/subscriptions").list("MediaSubscription"); len(l) != 1 || l[0].str("key") != key || l[0].child("MediaGrabOperation") != nil {
		t.Errorf("rules: %v", l)
	}
	if l := s.tree("GET", "/media/subscriptions/scheduled").list("MediaGrabOperation"); len(l) != 1 || l[0].str("key") != grab.str("key") {
		t.Errorf("scheduled: %v", l)
	}
	if l := s.tree("GET", "/media/grabbers/operations").list("MediaGrabOperation"); len(l) != 0 {
		t.Errorf("being recorded: %v", l)
	}
	for _, p := range s.tree("GET", "/"+epgID+"/grid").list("Metadata") {
		want := ""
		if p.str("title") == "Later & more" {
			want = key
		}
		if p.str("subscriptionID") != want || p.str("grandparentSubscriptionID") != "" {
			t.Errorf("%s is marked %q", p.str("title"), p.str("subscriptionID"))
		}
	}
	if m := s.tree("GET", "/media/providers/2/media/subscriptions/mapping/"+text(s.ids.brief(showNow))+","+text(s.ids.brief(showLater))+"?includeStorage=1").list("MediaSubscription"); len(m) != 1 || m[0].str("id") != key || m[0].str("itemRatingKey") != text(s.ids.brief(showLater)) || m[0].str("type") != "4" {
		t.Errorf("mapping: %v", m)
	}

	changed := s.tree("PUT", "/media/subscriptions/"+key+"?prefs%5BstartOffsetMinutes%5D=0").child("MediaSubscription")
	if changed.str("key") != key || option(changed, "startOffsetMinutes").str("value") != "0" || option(changed, "endOffsetMinutes").str("value") != "10" {
		t.Errorf("changed: %v", changed.attrs)
	}
	if w := s.get("DELETE", grab.str("key")); w.Code != 200 {
		t.Errorf("cancel: %d", w.Code)
	}
	if w := s.get("GET", "/media/subscriptions/"+key); w.Code != 404 {
		t.Errorf("after cancelling: %d", w.Code)
	}
}

func TestRecordShow(t *testing.T) {
	s, c := newRecorder(t)
	c.keep = 7
	show := s.templates(showLater)[1]
	channel := text(s.ids.num(channelGUID))
	if show.str("type") != "2" || show.str("title") != "All Episodes" || show.child("Directory").str("title") != "Show" || show.child("Directory").str("type") != "show" || show.str("selected") != "false" {
		t.Errorf("template: %v", show.attrs)
	}
	// Only the choices mediastorm has, and a name cannot break them.
	if got := option(show, "lineupChannel"); got.str("value") != channel || got.str("enumValues") != ":Any|"+channel+":Eins%3A HD%7C1" {
		t.Errorf("channels: %v", got.attrs)
	}
	if got := option(show, "autoDeletionItemPolicyUnwatchedLibrary"); got.str("value") != "7" || !strings.HasPrefix(got.str("enumValues"), "0:All episodes|10:10 latest episodes|7:7 latest episodes|5:") {
		t.Errorf("keep: %v", got.attrs)
	}
	made := s.tree("POST", s.save(show, "onlyNewAirings", "1", "autoDeletionItemPolicyUnwatchedLibrary", "3")).child("MediaSubscription")
	if got := c.asked[0]; got["RecordNewOnly"] != true || got["KeepUpTo"] != 3.0 || got["RecordAnyChannel"] != false {
		t.Errorf("asked for %v", got)
	}
	key := made.str("key")
	if made.str("type") != "2" || made.str("title") != "Show" || made.str("airingsType") != "New Airings Only" || option(made, "lineupChannel").str("enumValues") != channel+":Eins" {
		t.Errorf("made: %v", made.attrs)
	}
	// The core schedules an airing; it belongs to the show's rule.
	series := c.series["p1"][0]
	c.timers["p1"] = append(c.timers["p1"], c.booked(c.guide[1], map[string]any{"ProgramId": showLater, "SeriesTimerId": series["Id"]}, false))
	rules := s.tree("GET", "/media/subscriptions?includeGrabs=1").list("MediaSubscription")
	if len(rules) != 1 || len(rules[0].list("MediaGrabOperation")) != 1 || rules[0].child("MediaGrabOperation").str("mediaSubscriptionID") != key {
		t.Fatalf("rules: %v", rules)
	}
	p := s.tree("GET", "/"+epgID+"/metadata/"+text(s.ids.brief(showLater))).child("Metadata")
	if p.str("grandparentSubscriptionID") != key || p.str("grandparentSubscriptionType") != "2" || p.str("subscriptionID") != "" {
		t.Errorf("mark: %v", p.attrs)
	}
	// Cancelling one airing leaves the rule.
	if w := s.get("DELETE", rules[0].child("MediaGrabOperation").str("key")); w.Code != 200 || len(c.timers["p1"]) != 0 || len(c.series["p1"]) != 1 {
		t.Errorf("cancel one: %d", w.Code)
	}
	changed := s.tree("PUT", "/media/subscriptions/"+key+"?prefs%5BonlyNewAirings%5D=0&prefs%5BlineupChannel%5D="+channel).child("MediaSubscription")
	if changed.str("airingsType") != "New and Repeat Airings" || changed.str("key") != key {
		t.Errorf("changed: %v", changed.attrs)
	}
	if w := s.get("POST", "/media/subscriptions/process"); w.Code != 200 {
		t.Errorf("process: %d", w.Code)
	}
	if w := s.get("DELETE", "/media/subscriptions/"+key); w.Code != 200 || len(c.series["p1"]) != 0 {
		t.Errorf("delete: %d", w.Code)
	}

	made = s.tree("POST", s.save(show, "lineupChannel", "")).child("MediaSubscription")
	if c.asked[len(c.asked)-1]["RecordAnyChannel"] != true || option(made, "lineupChannel").str("value") != "" || option(made, "lineupChannel").str("enumValues") != ":Any" {
		t.Errorf("on any channel: %v", option(made, "lineupChannel").attrs)
	}
}

func TestWhatCannotBeRecorded(t *testing.T) {
	s, c := newRecorder(t)
	if l := s.templates(filmLater); len(l) != 1 || l[0].str("type") != "1" || l[0].child("Video").str("type") != "movie" {
		t.Errorf("a film: %v", l)
	}
	if l := s.templates(filmOver); len(l) != 0 {
		t.Errorf("a film that is over: %v", l)
	}
	if l := s.templates(showOver); len(l) != 1 || l[0].str("type") != "2" || l[0].str("selected") != "true" {
		t.Errorf("a show's episode that is over: %v", l)
	}
	one, show := s.templates(showLater)[0], s.templates(showLater)[1]
	film := s.templates(filmLater)[0]
	saved := func(id, kind string) string {
		return "/media/subscriptions?hints%5Bguid%5D=local%3A%2F%2F" + text(s.ids.brief(id)) + "&type=" + kind
	}
	unknown := "/media/subscriptions/template?guid=local%3A%2F%2F1234567"
	for _, x := range []struct {
		what, method, path string
		want               int
	}{
		{"an unknown programme's template", "GET", unknown, 404},
		{"no programme", "GET", "/media/subscriptions/template", 404},
		{"another server's guid", "GET", "/media/subscriptions/template?guid=plex%3A%2F%2Fepisode%2F1", 404},
		{"an unknown programme", "POST", "/media/subscriptions?hints%5Bguid%5D=local%3A%2F%2F1234567&type=4", 404},
		{"a programme that is over", "POST", saved(showOver, "4"), 404},
		{"a film as a show", "POST", saved(filmLater, "2"), 400},
		{"a season", "POST", saved(showLater, "3"), 400},
		{"no type", "POST", saved(showLater, ""), 400},
		{"too much padding", "POST", s.save(one, "startOffsetMinutes", "61"), 400},
		{"negative padding", "POST", s.save(one, "endOffsetMinutes", "-1"), 400},
		{"padding that is no number", "POST", s.save(one, "endOffsetMinutes", "x"), 400},
		{"keeping by days", "POST", s.save(show, "autoDeletionItemPolicyUnwatchedLibrary", "-7"), 400},
		{"another channel", "POST", s.save(show, "lineupChannel", "5"), 400},
		{"an unknown rule", "GET", "/media/subscriptions/5", 404},
		{"changing an unknown rule", "PUT", "/media/subscriptions/5?prefs%5BstartOffsetMinutes%5D=1", 404},
		{"deleting an unknown rule", "DELETE", "/media/subscriptions/5", 404},
		{"cancelling an unknown grab", "DELETE", "/media/grabbers/operations/recording-5", 404},
		{"the guide's name instead of its number", "GET", "/media/providers/" + epgID + "/media/subscriptions/mapping/5", 404},
	} {
		if w := s.get(x.method, x.path); w.Code != x.want {
			t.Errorf("%s: %d, want %d", x.what, w.Code, x.want)
		}
	}
	if len(c.asked) != 0 {
		t.Fatalf("something was planned: %v", c.asked)
	}
	// The second time is a conflict; so is a show with a rule already.
	s.tree("POST", s.save(one))
	s.tree("POST", s.save(show, "onlyNewAirings", "1"))
	s.tree("POST", s.save(film))
	for name, tpl := range map[string]*answer{"the programme": one, "the show": show, "the film": film} {
		if w := s.get("POST", s.save(tpl)); w.Code != http.StatusConflict {
			t.Errorf("%s again: %d", name, w.Code)
		}
	}
	// One channel's rule does not stand against one for all.
	if w := s.get("POST", s.save(show, "lineupChannel", "")); w.Code != 200 || len(c.series["p1"]) != 2 {
		t.Errorf("the show on any channel: %d", w.Code)
	}
}

func TestPlannedTwiceAtOnce(t *testing.T) {
	s, c := newRecorder(t)
	path := s.save(s.templates(showLater)[0])
	codes := make(chan int, 8)
	for range cap(codes) {
		go func() { codes <- s.get("POST", path).Code }()
	}
	made := 0
	for range cap(codes) {
		if <-codes == 200 {
			made++
		}
	}
	if made != 1 || len(c.timers["p1"]) != 1 {
		t.Fatalf("made %d, planned %d", made, len(c.timers["p1"]))
	}
}

func TestWhoMayRecord(t *testing.T) {
	s, c := newRecorder(t)
	made := s.tree("POST", s.save(s.templates(showLater)[0])).child("MediaSubscription")
	template := "/media/subscriptions/template?guid=local%3A%2F%2F" + text(s.ids.brief(showLater))
	save := s.save(s.templates(showLater)[1])
	rule, grab := "/media/subscriptions/"+made.str("key"), made.child("MediaGrabOperation").str("key")

	s.profile = "p2" // a child
	for _, x := range [][2]string{{"GET", template}, {"POST", save}, {"POST", "/media/subscriptions/process"}} {
		if w := s.get(x[0], x[1]); w.Code != http.StatusForbidden {
			t.Errorf("a child, %s %s: %d", x[0], x[1], w.Code)
		}
	}
	for _, profile := range []string{"p2", "p3"} { // neither sees or touches what others record
		s.profile = profile
		for _, x := range [][2]string{{"GET", rule}, {"PUT", rule}, {"DELETE", rule}, {"GET", grab}, {"DELETE", grab}} {
			if w := s.get(x[0], x[1]); w.Code != http.StatusNotFound {
				t.Errorf("%s, %s %s: %d", profile, x[0], x[1], w.Code)
			}
		}
		for _, path := range []string{"/media/subscriptions", "/media/subscriptions/scheduled", "/media/grabbers/operations", "/media/providers/2/media/subscriptions/mapping/" + text(s.ids.brief(showLater))} {
			if a := s.tree("GET", path); a.str("size") != "0" {
				t.Errorf("%s sees %s: %v", profile, path, a.attrs)
			}
		}
	}
	s.profile = "p3" // the same programme for another profile is no conflict
	s.tree("POST", s.save(s.templates(showLater)[0]))
	if len(c.timers["p1"]) != 1 || len(c.timers["p3"]) != 1 {
		t.Errorf("planned: %v", c.timers)
	}
	s.anonymous = true
	if w := s.get("POST", save); w.Code != http.StatusUnauthorized {
		t.Errorf("nobody: %d", w.Code)
	}
}

func TestRecordingNextToLiveTV(t *testing.T) {
	s, c := newRecorder(t)
	s.core.answer("GET /items/"+channelGUID, dto.BaseItemDto{ID: channelGUID, Name: "Eins", Type: dto.KindTvChannel})
	l := &live{id: "session-1", session: "abc", caller: jellyfinbridge.Caller{Profile: models.User{ID: "p1"}}, channel: dto.BaseItemDto{ID: channelGUID, Name: "Eins"}, created: time.Now(), touched: time.Now(),
		stream: &play{}}
	s.lives.add(l)
	watching := text(s.ids.brief("live:" + l.id))

	made := s.tree("POST", s.save(s.templates(showNow)[0])).child("MediaSubscription")
	grab := made.child("MediaGrabOperation")
	if grab.str("status") != "inprogress" || made.str("key") == watching {
		t.Fatalf("made: %v", made.attrs)
	}
	if n := asNumber(t, grab.str("percent")); n < 45 || n > 60 {
		t.Errorf("an hour of two is %d %%", n)
	}
	ops := s.tree("GET", "/media/grabbers/operations").list("MediaGrabOperation")
	if len(ops) != 2 || ops[0].str("mediaSubscriptionID") != watching || ops[0].str("rolling") != "true" || ops[1].str("key") != grab.str("key") || ops[1].str("rolling") != "" {
		t.Fatalf("operations: %v", ops)
	}
	if a := s.tree("GET", "/media/subscriptions/"+watching).child("MediaSubscription"); a.str("key") != watching || a.child("Timeline") == nil {
		t.Errorf("the live session: %v", a.attrs)
	}
	for _, method := range []string{"PUT", "DELETE"} {
		if w := s.get(method, "/media/subscriptions/"+watching); w.Code != 404 {
			t.Errorf("%s on a live session's rule: %d", method, w.Code)
		}
	}
	if a := s.tree("GET", "/media/subscriptions"); a.str("size") != "1" {
		t.Errorf("rules: %v", a.attrs)
	}
	if a := s.tree("GET", grab.str("key")).child("MediaGrabOperation"); a.str("id") != grab.str("id") {
		t.Errorf("one operation: %v", a.attrs)
	}
	// It runs: it can end later, not begin earlier.
	rule := "/media/subscriptions/" + made.str("key")
	if w := s.get("PUT", rule+"?prefs%5BstartOffsetMinutes%5D=9"); w.Code != http.StatusConflict {
		t.Errorf("begin earlier: %d", w.Code)
	}
	if a := s.tree("PUT", rule+"?prefs%5BstartOffsetMinutes%5D=2&prefs%5BendOffsetMinutes%5D=9").child("MediaSubscription"); option(a, "endOffsetMinutes").str("value") != "9" {
		t.Errorf("end later: %v", a.attrs)
	}
	if w := s.get("DELETE", grab.str("key")); w.Code != 200 || len(c.timers["p1"]) != 0 {
		t.Errorf("cancel: %d", w.Code)
	}
	if a := s.tree("GET", "/media/grabbers/operations"); a.str("size") != "1" {
		t.Errorf("the live session is left: %v", a.attrs)
	}
}

func asNumber(t *testing.T, v string) (n int) {
	t.Helper()
	if _, err := fmt.Sscan(v, &n); err != nil {
		t.Fatalf("%q is no number", v)
	}
	return n
}

// The guide does not know every programme any more.
func TestRecordingWithoutGuide(t *testing.T) {
	s, c := newRecorder(t)
	begin := time.Now().Add(time.Hour).Truncate(time.Second)
	c.timers["p1"] = []map[string]any{{"Id": "b1", "Name": "By hand", "Status": "New", "ChannelId": secondGUID, "ChannelName": "Zwei", "StartDate": begin, "EndDate": begin.Add(time.Hour), "KeepUntil": "UntilDeleted"},
		// Its rule was made between the two reads.
		{"Id": "b2", "Name": "Left over", "Status": "New", "SeriesTimerId": "b9", "StartDate": begin, "EndDate": begin.Add(time.Hour)}}
	rules := s.tree("GET", "/media/subscriptions?includeGrabs=1").list("MediaSubscription")
	if len(rules) != 2 || rules[0].str("title") != "By hand" || rules[1].child("MediaGrabOperation").str("mediaSubscriptionID") != rules[1].str("key") {
		t.Fatalf("rules: %v", rules)
	}
	m := rules[0].child("MediaGrabOperation").child("Metadata").child("Media")
	if m.str("beginsAt") != text(begin.Unix()) || m.str("duration") != "3600000" || m.str("channelIdentifier") != text(s.ids.num(secondGUID)) {
		t.Errorf("when and where: %v", m.attrs)
	}
}

func TestKeepsMediastormHasBesides(t *testing.T) {
	for until, want := range map[string]string{"UntilDeleted": "0:All episodes|", "UntilWatched": "0:Until watched|", "UntilDate": "0:For some days|", "UntilSpaceNeeded": "0:Until space is needed|"} {
		if got := keepChoices(timer{KeepUntil: until}); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %s", until, got)
		}
	}
}

// Old apps read XML. Every route answers it, with the same names.
func TestRecordingsAsXML(t *testing.T) {
	s, _ := newRecorder(t)
	save := s.save(s.templates(showLater)[0])
	get := func(method, path string) string {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("X-Plex-Token", "plex-p1")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/xml") {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Header().Get("Content-Type"))
		}
		if err := xml.Unmarshal(w.Body.Bytes(), new(struct{})); err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return w.Body.String()
	}
	has := func(body string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(body, p) {
				t.Errorf("without %s:\n%s", p, body)
			}
		}
	}
	has(get("GET", "/media/subscriptions/template?guid=local%3A%2F%2F"+text(s.ids.brief(showLater))), "<SubscriptionTemplate>", `<MediaSubscription type="4"`, `selected="1"`, "<Video ", "<Directory ", `<Setting id="startOffsetMinutes"`)
	has(get("POST", save), "<MediaSubscription key=", "<MediaGrabOperation ", `subscriptionType="4"`)
	key := s.tree("GET", "/media/subscriptions").child("MediaSubscription").str("key")
	has(get("GET", "/media/subscriptions"), `<MediaSubscription key="`+key+`"`)
	has(get("GET", "/media/subscriptions/"+key+"?includeGrabs=1"), "<MediaGrabOperation ")
	has(get("GET", "/media/subscriptions/scheduled"), "<MediaGrabOperation ", `status="scheduled"`, "<Video ", "<Media ")
	has(get("GET", "/media/grabbers/operations"), `<MediaContainer size="0"`)
	has(get("GET", "/media/providers/2/media/subscriptions/mapping/"+text(s.ids.brief(showLater))), `id="`+key+`"`)
	has(get("PUT", "/media/subscriptions/"+key+"?prefs%5BendOffsetMinutes%5D=1"), `<Setting id="endOffsetMinutes"`, `value="1"`)
}

// Only a linked account with a Plex Pass has the features the official apps
// look for. Who asks without them is served all the same.
func TestRecordingIsNoPlexPass(t *testing.T) {
	s, _ := newRecorder(t)
	for _, x := range []struct {
		token string
		pass  bool
	}{{"", false}, {"", true}, {"linked", false}, {"linked", true}} {
		s.link.mu.Lock()
		s.link.st.ServerToken, s.link.st.Subscription = x.token, x.pass
		s.link.mu.Unlock()
		a := s.tree("GET", "/media/providers")
		offered := false
		for _, p := range a.list("MediaProvider") {
			for _, f := range p.list("Feature") {
				offered = offered || f.str("type") == "subscribe"
			}
		}
		want := x.token != "" && x.pass
		if offered != want || slices.Contains(strings.Split(a.str("ownerFeatures"), ","), "dvr") != want {
			t.Errorf("linked %v, pass %v: offered %v, %s", x.token != "", x.pass, offered, a.str("ownerFeatures"))
		}
	}
}

func TestLibraryHearsOfRecordings(t *testing.T) {
	old := recordingInterval
	recordingInterval = 10 * time.Millisecond
	t.Cleanup(func() { recordingInterval = old })
	s, _ := newRecorder(t)
	var mu sync.Mutex
	failing := false
	items := []dto.BaseItemDto{{ID: "e1", Name: "Kept", Status: "Completed"}, {ID: "e2", Name: "Running", Status: "InProgress"}}
	asked := 0
	s.core.handle("GET /livetv/recordings", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if failing {
			http.Error(w, "database", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(dto.QueryResult[dto.BaseItemDto]{Items: items})
	})
	set := func(now ...dto.BaseItemDto) {
		mu.Lock()
		defer mu.Unlock()
		items = now
	}
	reads := func() int { mu.Lock(); defer mu.Unlock(); return asked }
	settle := func() {
		for from := reads(); reads() < from+3; {
			time.Sleep(time.Millisecond)
		}
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Plex-Token", "plex-p1")
	var first, second func()
	s.auth(func(_ http.ResponseWriter, r *http.Request) {
		first, second = s.watchRecordings(r), s.watchRecordings(r)
	})(httptest.NewRecorder(), r)
	l, leave := s.events.listen(s.Server, "p1")
	defer leave()
	next := func() map[string]any {
		t.Helper()
		select {
		case n := <-l.out:
			var e struct{ TimelineEntry []map[string]any }
			_ = json.Unmarshal(n.body, &e)
			return e.TimelineEntry[0]
		case <-time.After(5 * time.Second):
			t.Fatal("nothing was announced")
			return nil
		}
	}
	settle()
	if len(l.out) != 0 {
		t.Fatal("what was there is news")
	}
	set(items[0], dto.BaseItemDto{ID: "e2", Name: "Running", Status: "Completed"})
	if e := next(); e["title"] != "Running" || e["type"] != 1.0 || e["state"] != 5.0 || e["sectionID"] != text(s.ids.num(viewGUID)) || e["itemID"] != text(s.ids.num("e2")) {
		t.Errorf("ended: %v", e)
	}
	set(dto.BaseItemDto{ID: "e2", Name: "Running", Status: "Completed"})
	if e := next(); e["title"] != "Kept" || e["type"] != -1.0 {
		t.Errorf("deleted: %v", e)
	}
	settle()
	if len(l.out) != 0 {
		t.Error("announced twice")
	}
	fail := func(now bool) { mu.Lock(); defer mu.Unlock(); failing = now }
	fail(true) // however often: that is no news
	settle()
	fail(false)
	settle()
	if len(l.out) != 0 {
		t.Error("what could not be read is announced")
	}
	first() // the second app is still there
	set()
	if e := next(); e["title"] != "Running" || e["type"] != -1.0 {
		t.Errorf("the last one deleted: %v", e)
	}
	second()
	time.Sleep(30 * time.Millisecond)
	n := reads()
	time.Sleep(50 * time.Millisecond)
	if reads() != n {
		t.Error("still looking without an app")
	}
}
