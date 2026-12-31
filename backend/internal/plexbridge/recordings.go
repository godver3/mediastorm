package plexbridge

import (
	"cmp"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/services/recordings"
)

// Recording. Plex calls a rule a subscription and each airing it records a
// grab. The core has both: a series timer is a rule for a show, a timer that
// belongs to none is a rule for one programme, and every timer is a grab.
// Who may record, and whose recordings somebody sees, the core decides.
//
// Watching live TV uses the same two paths for its sessions (live.go). Their
// numbers are derived from other keys, and a grab's id begins with grabID, so
// neither is taken for the other.

const (
	timersPath = "/livetv/timers"
	seriesPath = "/livetv/seriestimers"
	grabID     = "recording-"
)

// timer is a timer or series timer of the core.
type timer struct {
	ID, Name, Overview, Status, KeepUntil string
	ChannelID, ChannelName                string
	ChannelPrimaryImageTag                string
	ProgramID, SeriesTimerID              string
	StartDate, EndDate                    *time.Time
	PrePaddingSeconds, PostPaddingSeconds int
	KeepUpTo                              int
	RecordAnyChannel, RecordNewOnly       bool
	ProgramInfo                           *dto.BaseItemDto
	ParentPrimaryImageItemID              string
	ParentPrimaryImageTag                 string
}

// rule is one of the profile's recording rules.
type rule struct {
	timer
	series bool
	number int64
	grabs  []timer // the airings it records
}

func (ru rule) path() string {
	if ru.series {
		return seriesPath + "/" + ru.ID
	}
	return timersPath + "/" + ru.ID
}

func (s *Server) seriesNumber(id string) int64 { return s.ids.brief("rule:" + id) }
func (s *Server) timerNumber(id string) int64  { return s.ids.brief("timer:" + id) }

// ruleOf is the number of the rule that records a timer.
func (s *Server) ruleOf(t timer) int64 {
	if t.SeriesTimerID != "" {
		return s.seriesNumber(t.SeriesTimerID)
	}
	return s.timerNumber(t.ID)
}

func (s *Server) timers(r *http.Request, path string) ([]timer, error) {
	var res struct{ Items []timer }
	err := s.core(r, http.MethodGet, path, nil, nil, &res)
	return res.Items, err
}

// rules lists the profile's rules with what they record.
func (s *Server) rules(r *http.Request) ([]rule, error) {
	timers, err := s.timers(r, timersPath)
	if err != nil {
		return nil, err
	}
	series, err := s.timers(r, seriesPath)
	if err != nil {
		return nil, err
	}
	var out []rule
	for _, t := range series {
		out = append(out, rule{timer: t, series: true, number: s.seriesNumber(t.ID)})
	}
	for _, t := range timers {
		if i := slices.IndexFunc(out, func(ru rule) bool { return ru.series && ru.ID == t.SeriesTimerID }); i >= 0 {
			out[i].grabs = append(out[i].grabs, t)
			continue
		}
		t.SeriesTimerID = ""
		out = append(out, rule{timer: t, number: s.timerNumber(t.ID), grabs: []timer{t}})
	}
	return out, nil
}

// defaults are the settings a new rule begins with: the profile's.
func (s *Server) defaults(r *http.Request, programme string) (timer, error) {
	q := url.Values{}
	if programme != "" {
		q.Set("programId", programme)
	}
	var t timer
	err := s.core(r, http.MethodGet, timersPath+"/defaults", q, nil, &t)
	return t, err
}

// mayRecord answers 403 for a profile that may not record.
func (s *Server) mayRecord(w http.ResponseWriter, r *http.Request) bool {
	var user dto.UserDto
	if err := s.core(r, http.MethodGet, "/users/me", nil, nil, &user); err != nil {
		failWith(w, err)
		return false
	}
	if user.Policy == nil || !user.Policy.EnableLiveTvManagement {
		fail(w, http.StatusForbidden)
		return false
	}
	return true
}

// programme finds the programme a guid of the guide names.
func (s *Server) programme(w http.ResponseWriter, r *http.Request, guid string) (dto.BaseItemDto, bool) {
	id, ok := s.guid(strings.TrimPrefix(guid, "local://"))
	if !ok {
		fail(w, http.StatusNotFound)
		return dto.BaseItemDto{}, false
	}
	it, err := s.item(r, id)
	switch {
	case err != nil:
		failWith(w, err)
	case it.Type != dto.KindProgram || it.StartDate == nil || it.EndDate == nil:
		fail(w, http.StatusNotFound)
	default:
		return it, true
	}
	return it, false
}

func isMovie(it dto.BaseItemDto) bool { return it.IsMovie != nil && *it.IsMovie }

func over(it dto.BaseItemDto) bool { return !it.EndDate.After(time.Now()) }

// handleRules lists the rules and makes new ones.
func (s *Server) handleRules(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		s.newRule(w, r)
		return
	}
	rules, err := s.rules(r)
	if err != nil {
		failWith(w, err)
		return
	}
	s.replyRules(w, r, rules)
}

func (s *Server) replyRules(w http.ResponseWriter, r *http.Request, rules []rule) {
	describe, err := s.describeRule(r)
	if err != nil {
		failWith(w, err)
		return
	}
	c := container()
	for _, ru := range rules {
		c.add(describe(ru))
	}
	reply(w, r, c)
}

// newRule records a programme, or every airing of its show.
func (s *Server) newRule(w http.ResponseWriter, r *http.Request) {
	if !s.mayRecord(w, r) {
		return
	}
	// The core would record a programme twice when asked twice.
	lock, _ := s.booking.LoadOrStore(who(r).Profile.ID, new(sync.Mutex))
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	it, ok := s.programme(w, r, cmp.Or(param(r, "hints[guid]"), param(r, "hints[ratingKey]")))
	if !ok {
		return
	}
	kind := cmp.Or(param(r, "type"), param(r, "hints[type]"))
	series := kind == "2"
	if !series && kind != "1" && kind != "4" || series && isMovie(it) {
		fail(w, http.StatusBadRequest)
		return
	}
	if !series && over(it) {
		fail(w, http.StatusNotFound)
		return
	}
	def, err := s.defaults(r, it.ID)
	if err != nil {
		failWith(w, err)
		return
	}
	ask, ok := s.wishes(r, def, series, true)
	if !ok {
		fail(w, http.StatusBadRequest)
		return
	}
	ask["ProgramId"] = it.ID
	rules, err := s.rules(r)
	if err != nil {
		failWith(w, err)
		return
	}
	everywhere, _ := ask["RecordAnyChannel"].(bool)
	known := map[string]timer{}
	for _, ru := range rules {
		known[ru.path()] = ru.timer
		if series && ru.series && (ru.RecordAnyChannel || !everywhere) && (ru.ID == it.SeriesTimerID || ru.covers(it)) ||
			!series && slices.ContainsFunc(ru.grabs, func(t timer) bool { return t.records(it) }) {
			fail(w, http.StatusConflict)
			return
		}
	}
	path := timersPath
	if series {
		path = seriesPath
	}
	if err := s.core(r, http.MethodPost, path, nil, ask, nil); err != nil {
		failWith(w, err)
		return
	}
	if rules, err = s.rules(r); err != nil {
		failWith(w, err)
		return
	}
	for _, ru := range rules {
		// The core may have switched a rule on another channel with the same
		// guide between new and all airings instead of making a second one.
		old, had := known[ru.path()]
		if ru.series == series && (series && (!had || old.RecordNewOnly != ru.RecordNewOnly) && ru.named(it) || !series && !had && ru.records(it)) {
			s.replyRules(w, r, []rule{ru})
			return
		}
	}
	fail(w, http.StatusServiceUnavailable) // gone again already
}

// records reports whether a timer is for this airing, which the guide may
// have moved a little since.
func (t timer) records(it dto.BaseItemDto) bool {
	return t.ChannelID == it.ChannelID && t.StartDate != nil && t.StartDate.Sub(*it.StartDate).Abs() < 2*time.Minute
}

// covers reports whether a series timer is for the programme's show.
func (t timer) covers(it dto.BaseItemDto) bool {
	return (t.RecordAnyChannel || t.ChannelID == it.ChannelID) && t.named(it)
}

func (t timer) named(it dto.BaseItemDto) bool {
	return recordings.RuleMatchesTitle(models.RecordingRule{MatchType: models.RecordingRuleMatchTitle, Pattern: t.Name}, it.Name)
}

// handleRule reads, changes and ends a rule. A live session has one too,
// which can only be read.
func (s *Server) handleRule(w http.ResponseWriter, r *http.Request) {
	id := pathVar(r, "id")
	if s.lives.find(who(r), func(l *live) bool { return text(s.ids.brief("live:"+l.id)) == id }) != nil && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		s.handleSubscription(w, r)
		return
	}
	find := func() (rule, bool) {
		rules, err := s.rules(r)
		if err != nil {
			failWith(w, err)
			return rule{}, false
		}
		if i := slices.IndexFunc(rules, func(ru rule) bool { return text(ru.number) == id }); i >= 0 {
			return rules[i], true
		}
		fail(w, http.StatusNotFound)
		return rule{}, false
	}
	ru, ok := find()
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if err := s.core(r, http.MethodDelete, ru.path(), nil, nil, nil); err != nil {
			failWith(w, err)
			return
		}
		done(w)
		return
	case http.MethodPut:
		ask, ok := s.wishes(r, ru.timer, ru.series, false)
		if !ok {
			fail(w, http.StatusBadRequest)
			return
		}
		if err := s.core(r, http.MethodPost, ru.path(), nil, ask, nil); err != nil {
			failWith(w, err)
			return
		}
		if ru, ok = find(); !ok {
			return
		}
	}
	s.replyRules(w, r, []rule{ru})
}

// handleProcess is "look for new airings": mediastorm does that by itself when
// a rule changes and every few minutes.
func (s *Server) handleProcess(w http.ResponseWriter, r *http.Request) {
	if s.mayRecord(w, r) {
		done(w)
	}
}

// handleMapping tells which rules record some programmes of the guide.
func (s *Server) handleMapping(w http.ResponseWriter, r *http.Request) {
	rules, err := s.rules(r)
	if err != nil {
		failWith(w, err)
		return
	}
	describe, err := s.describeRule(r)
	if err != nil {
		failWith(w, err)
		return
	}
	var guids []string
	for _, key := range strings.Split(pathVar(r, "keys"), ",") {
		if guid, ok := s.guid(key); ok {
			guids = append(guids, guid)
		}
	}
	c := container()
	if len(guids) == 0 || len(rules) == 0 {
		reply(w, r, c)
		return
	}
	var items []dto.BaseItemDto
	for part := range slices.Chunk(guids, 200) { // the core looks up no more at once
		some, err := s.list(r, "/items", url.Values{"ids": {strings.Join(part, ",")}})
		if err != nil {
			failWith(w, err)
			return
		}
		items = append(items, some...)
	}
	for _, it := range items {
		if it.Type != dto.KindProgram || it.StartDate == nil {
			continue
		}
		// What is planned says it best; a rule just made has planned nothing yet.
		i := slices.IndexFunc(rules, func(ru rule) bool {
			return slices.ContainsFunc(ru.grabs, func(t timer) bool { return t.records(it) })
		})
		if i < 0 {
			i = slices.IndexFunc(rules, func(ru rule) bool { return ru.series && !ru.RecordNewOnly && ru.covers(it) })
		}
		if i >= 0 {
			c.add(describe(rules[i]).set("id", rules[i].number).set("itemRatingKey", text(s.ids.brief(it.ID))))
		}
	}
	reply(w, r, c)
}
