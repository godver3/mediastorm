package plexbridge

import (
	"net/http"
	"net/url"
	"strconv"

	"novastream/internal/jellyfinbridge/dto"
)

// How rules, and what could become one, are described to apps.

// handleTemplate says what can be recorded of a programme, and how. No
// template: nothing of it can be any more.
func (s *Server) handleTemplate(w http.ResponseWriter, r *http.Request) {
	if !s.mayRecord(w, r) {
		return
	}
	it, ok := s.programme(w, r, param(r, "guid"))
	if !ok {
		return
	}
	def, err := s.defaults(r, it.ID)
	if err != nil {
		failWith(w, err)
		return
	}
	c, t, target := container(), el("SubscriptionTemplate"), s.target(r)
	for _, series := range []bool{false, true} {
		if series && isMovie(it) || !series && over(it) {
			continue
		}
		kind, title := kindOf(it, series), "This Episode"
		switch kind {
		case 1:
			title = "This Movie"
		case 2:
			title = "All Episodes"
		}
		hint := s.hint(r, it, series)
		q := url.Values{"params[mediaProviderID]": {"2"}, "params[airingChannels]": {text(s.ids.num(it.ChannelID))}}
		for _, a := range hint.attrs {
			q.Set("hints["+a.name+"]", attrText(a.value))
		}
		q.Set("hints[guid]", "local://"+text(s.ids.brief(it.ID))) // the show itself has none
		q.Set("hints[type]", strconv.Itoa(kind))
		n := el("MediaSubscription").set("type", kind).set("title", title).set("selected", len(t.kids) == 0).set("parameters", q.Encode())
		if series {
			n.set("airingsType", airings(def.RecordNewOnly))
		}
		t.add(target(n).add(hint).add(s.options(def, def, series, true)...))
	}
	if len(t.kids) > 0 {
		c.add(t)
	}
	reply(w, r, c)
}

// kindOf is Plex's number for what a rule records.
func kindOf(it dto.BaseItemDto, series bool) int {
	switch {
	case series:
		return 2
	case isMovie(it):
		return 1
	}
	return 4
}

func airings(newOnly bool) string {
	if newOnly {
		return "New Airings Only"
	}
	return "New and Repeat Airings"
}

// target returns what names the library recordings go to: always the one of
// the profile's recordings, whichever an app picks.
func (s *Server) target(r *http.Request) func(*node) *node {
	for _, sec := range s.sections(r) {
		if sec.video {
			dir := s.sectionNode(sec).all("Location")[0]
			return func(n *node) *node {
				return n.set("targetLibrarySectionID", sec.num).set("targetSectionLocationID", dir.get("id")).
					set("librarySectionTitle", sec.title).set("locationPath", dir.get("path"))
			}
		}
	}
	return func(n *node) *node { return n }
}

// hint describes what a rule looks for.
func (s *Server) hint(r *http.Request, it dto.BaseItemDto, series bool) *node {
	p := s.programmeNode(r, it)
	if series {
		return el("Directory").set("type", "show").set("title", it.Name).opt("thumb", p.str("thumb")).one()
	}
	n := el("Video")
	for _, a := range p.attrs {
		switch a.name {
		case "ratingKey", "guid", "type", "title", "grandparentTitle", "grandparentThumb", "parentTitle", "index", "parentIndex", "year", "thumb":
			n.set(a.name, a.value)
		}
	}
	return n.one()
}

// describeRule returns what writes rules for one answer.
func (s *Server) describeRule(r *http.Request) (func(rule) *node, error) {
	def, err := s.defaults(r, "")
	if err != nil {
		return nil, err
	}
	target, grabs := s.target(r), flag(r, "includeGrabs")
	return func(ru rule) *node {
		n, it := el("MediaSubscription").set("key", text(ru.number)), airing(ru.timer)
		n.set("type", kindOf(it, ru.series))
		title, hint := ru.Name, (*node)(nil)
		if ru.series {
			n.set("airingsType", airings(ru.RecordNewOnly))
			hint = el("Directory").set("type", "show").set("title", ru.Name)
			if tag := ru.ParentPrimaryImageTag; tag != "" {
				hint.set("thumb", "/library/metadata/"+text(s.ids.brief(ru.ParentPrimaryImageItemID))+"/thumb/"+version(tag))
			}
			hint.one()
		} else {
			if it.EpisodeTitle != "" && it.EpisodeTitle != it.Name {
				title += " - " + it.EpisodeTitle
			}
			hint = s.hint(r, it, false)
		}
		target(n.set("title", title)).add(hint).add(s.options(ru.timer, def, ru.series, false)...)
		if grabs {
			for _, t := range ru.grabs {
				n.add(s.grabNode(r, t))
			}
		}
		return n
	}, nil
}

// airing is the programme a timer records; the guide may not know it any more.
func airing(t timer) dto.BaseItemDto {
	it := dto.BaseItemDto{ID: "timer:" + t.ID, Name: t.Name, Overview: t.Overview, ChannelID: t.ChannelID, ChannelName: t.ChannelName,
		ChannelPrimaryImageTag: t.ChannelPrimaryImageTag, StartDate: t.StartDate, EndDate: t.EndDate}
	if t.ProgramInfo != nil {
		it = *t.ProgramInfo
	} else if t.StartDate != nil && t.EndDate != nil {
		ticks := int64(t.EndDate.Sub(*t.StartDate) / 100)
		it.RunTimeTicks = &ticks
	}
	it.TimerID, it.SeriesTimerID = t.ID, t.SeriesTimerID
	return it
}

// marks tells apps which rule records a programme of the guide.
func (s *Server) marks(n *node, it dto.BaseItemDto) {
	switch {
	case it.SeriesTimerID != "":
		n.set("grandparentSubscriptionID", s.seriesNumber(it.SeriesTimerID)).set("grandparentSubscriptionType", 2)
	case it.TimerID != "":
		n.set("subscriptionID", s.timerNumber(it.TimerID)).set("subscriptionType", kindOf(it, false))
	}
}
