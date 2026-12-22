package plexbridge

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"novastream/models"
)

// The settings of a recording rule. Only those are offered that mediastorm's
// recorder follows; what Plex has besides (resolution, time slot, replacing,
// removing commercials) is left out.

// maxPadding is how many minutes mediastorm records before and after at most.
const maxPadding = 60

// minutes rounds up: less than a minute is not nothing.
func minutes(seconds int) int { return (seconds + 59) / 60 }

// labelled encodes a choice's label, which must not contain the separators.
var labelled = strings.NewReplacer("%", "%25", ":", "%3A", "|", "%7C")

// options writes a rule's settings. fresh: the rule is yet to be made.
func (s *Server) options(have, def timer, series, fresh bool) []*node {
	var out []*node
	setting := func(id, label, summary, kind, value, standard, choices string) {
		out = append(out, el("Setting").set("id", id).set("label", label).set("summary", summary).set("type", kind).set("default", standard).set("value", value).
			set("hidden", label == "").set("advanced", false).set("group", "").opt("enumValues", choices))
	}
	number := func(id, label, summary string, value, standard int, choices string) {
		setting(id, label, summary, "int", strconv.Itoa(value), strconv.Itoa(standard), choices)
	}
	if series {
		only := map[bool]int{true: 1}
		number("onlyNewAirings", "Airings", "Choose whether to record repeats too.", only[have.RecordNewOnly], only[def.RecordNewOnly],
			"0:New and Repeat Airings|1:New Airings Only")
		number("autoDeletionItemPolicyUnwatchedLibrary", "Keep", "Set how many recordings of this show to keep.", have.KeepUpTo, def.KeepUpTo, keepChoices(have))
		key, choices := s.limit(have), ":Any"
		if key != "" {
			choices = key + ":" + labelled.Replace(have.ChannelName)
			if fresh { // a rule cannot move to other channels later
				choices = ":Any|" + choices
			}
		}
		setting("lineupChannel", "Limit to channel", "Choose whether to record from this channel only.", "text", key, key, choices)
	}
	number("startOffsetMinutes", "Minutes before start", "Begin recording this many minutes early (at most 60).", minutes(have.PrePaddingSeconds), minutes(def.PrePaddingSeconds), "")
	number("endOffsetMinutes", "Minutes after end", "Go on recording for this many minutes (at most 60).", minutes(have.PostPaddingSeconds), minutes(def.PostPaddingSeconds), "")
	setting("oneShot", "", "", "bool", strconv.FormatBool(!series), "false", "")
	return out
}

// limit is the channel a rule is limited to as the setting's value, "" for
// any. The profile may not see the channel (any more): then it is "0".
func (s *Server) limit(t timer) string {
	if t.RecordAnyChannel {
		return ""
	}
	return text(s.ids.num(t.ChannelID))
}

// keepChoices lists how many recordings a show may keep. mediastorm also
// keeps by days, until watched and until space is needed, which the core can
// name but not set: such a rule has that in the place of "all".
func keepChoices(have timer) string {
	counts := []int{0, 10, 5, 3, 1}
	if !slices.Contains(counts, have.KeepUpTo) {
		counts = append(counts, have.KeepUpTo)
		slices.SortFunc(counts[1:], func(a, b int) int { return b - a })
	}
	var out []string
	for _, n := range counts {
		label := strconv.Itoa(n) + " latest episodes"
		switch n {
		case 0:
			label = "All episodes"
			if have.KeepUpTo == 0 {
				switch have.KeepUntil {
				case "UntilWatched":
					label = "Until watched"
				case "UntilSpaceNeeded":
					label = "Until space is needed"
				case "UntilDate":
					label = "For some days"
				}
			}
		case 1:
			label = "Latest episode"
		}
		out = append(out, strconv.Itoa(n)+":"+label)
	}
	return strings.Join(out, "|")
}

// wishes translates the settings an app sends for the core; false: one has a
// value it cannot have. Settings that were not offered are ignored.
func (s *Server) wishes(r *http.Request, have timer, series, fresh bool) (map[string]any, bool) {
	ask, q := map[string]any{}, r.URL.Query()
	number := func(id string, most int) (n int, sent, ok bool) {
		v := q.Get("prefs[" + id + "]")
		if v == "" {
			return 0, false, true
		}
		n, err := strconv.Atoi(v)
		return n, true, err == nil && n >= 0 && n <= most
	}
	for _, p := range []struct {
		id, name string
		seconds  int
	}{{"startOffsetMinutes", "PrePaddingSeconds", have.PrePaddingSeconds}, {"endOffsetMinutes", "PostPaddingSeconds", have.PostPaddingSeconds}} {
		n, sent, ok := number(p.id, maxPadding)
		if !ok {
			return nil, false
		}
		if sent && n != minutes(p.seconds) {
			p.seconds = n * 60
		}
		if sent {
			ask[p.name] = p.seconds
		}
	}
	if !series {
		return ask, true
	}
	if n, sent, ok := number("onlyNewAirings", 1); !ok {
		return nil, false
	} else if sent {
		ask["RecordNewOnly"] = n == 1
	}
	if n, sent, ok := number("autoDeletionItemPolicyUnwatchedLibrary", models.MaxRecordingKeepN); !ok {
		return nil, false
	} else if sent {
		ask["KeepUpTo"] = n
	}
	if q.Has("prefs[lineupChannel]") {
		key := q.Get("prefs[lineupChannel]")
		if key != s.limit(have) && (key != "" || !fresh) {
			return nil, false
		}
		ask["RecordAnyChannel"] = key == ""
	}
	return ask, true
}
