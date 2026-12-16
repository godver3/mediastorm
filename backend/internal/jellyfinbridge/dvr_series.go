package jellyfinbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// --- series timer settings mediastorm cannot honour -------------------------

// seriesTimerEdit is the part of a series timer edit mediastorm's recording
// rules have no setting for.
type seriesTimerEdit struct {
	RecordAnyChannel      *bool    `json:"RecordAnyChannel"`
	RecordAnyTime         *bool    `json:"RecordAnyTime"`
	SkipEpisodesInLibrary *bool    `json:"SkipEpisodesInLibrary"`
	Days                  []string `json:"Days"`
}

// seriesTimerEditSupported refuses a series timer edit that asks for what a
// recording rule cannot do: another channel scope, set times, some days
// only, or skipping episodes already in the library. Saved quietly, the
// editor would show the change while the rule went on recording as before.
// Clients post back the whole series timer, so only values that differ
// from what the bridge reports count. The body stays readable for the
// handler; an unknown series timer is left to it.
func (s *Server) seriesTimerEditSupported(w http.ResponseWriter, r *http.Request, p *principal) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil {
		return true // the handler reports the body
	}
	var edit seriesTimerEdit
	if json.Unmarshal(raw, &edit) != nil {
		return true
	}
	rule, ok := s.ruleByCompactID(r.Context(), p, pathVar(r, "id"))
	if !ok {
		return true
	}
	msg := ""
	switch {
	case edit.RecordAnyChannel != nil && *edit.RecordAnyChannel != rule.AllChannels:
		msg = "A series recording cannot change between one channel and all channels; record the series again instead"
	case edit.RecordAnyTime != nil && !*edit.RecordAnyTime:
		msg = "Series recordings record every airing; they cannot be limited to a time"
	case len(edit.Days) > 0 && !everyDay(edit.Days):
		msg = "Series recordings record every day; they cannot be limited to some days"
	case edit.SkipEpisodesInLibrary != nil && *edit.SkipEpisodesInLibrary:
		msg = "Series recordings cannot skip episodes already in the library"
	}
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return false
	}
	return true
}

func everyDay(days []string) bool {
	seen := map[string]bool{}
	for _, d := range days {
		for _, day := range allDays {
			if strings.EqualFold(strings.TrimSpace(d), day) {
				seen[day] = true
			}
		}
	}
	return len(seen) == len(allDays)
}

// --- series timer pictures ---------------------------------------------------

// seriesTimerImageAhead is how far ahead an airing may be to lend a series
// timer its picture.
const seriesTimerImageAhead = 48 * time.Hour

// seriesTimerImageTTL is how long a series timer keeps the picture found
// for it: the timer list is opened often, the guide changes slowly.
const seriesTimerImageTTL = 15 * time.Minute

// maxSeriesTimerImages bounds the remembered pictures (all profiles).
const maxSeriesTimerImages = 2000

// seriesTimerImage is the picture found for a series timer ("" for none).
type seriesTimerImage struct {
	at          time.Time
	itemID, tag string
}

func seriesTimerImageKey(profileID string, rule models.RecordingRule) string {
	return strings.Join([]string{profileID, rule.ID, rule.Pattern, string(rule.MatchType), strconv.FormatBool(rule.AllChannels), rule.ChannelID, rule.TvgID}, "|")
}

// withSeriesTimerImages gives series timers the picture of an upcoming
// airing (one with a programme image first), as Jellyfin does: series
// timer cards otherwise show a blank tile. rules[i] belongs to timers[i].
// Pictures are remembered for a while, so the guide is read only for
// timers new to the list (and only on their channels).
func (s *Server) withSeriesTimerImages(ctx context.Context, p *principal, timers []timerInfo, rules []models.RecordingRule) {
	if len(timers) == 0 || s.deps.EPG == nil {
		return
	}
	now := time.Now()
	cache := &s.livetv
	var missing []int
	cache.imagesMu.Lock()
	for i, rule := range rules {
		if img, ok := cache.images[seriesTimerImageKey(p.Profile.ID, rule)]; ok && now.Sub(img.at) < seriesTimerImageTTL {
			timers[i].ParentPrimaryImageItemID, timers[i].ParentPrimaryImageTag = img.itemID, img.tag
		} else {
			missing = append(missing, i)
		}
	}
	cache.imagesMu.Unlock()
	if len(missing) == 0 {
		return
	}
	channels := numberedChannels(s.liveChannels(ctx, p))
	scope := make(map[int][]numberedChannel, len(missing))
	wanted := map[string]bool{}
	for _, i := range missing {
		rule := rules[i]
		for _, nc := range channels {
			if nc.ch.TvgID != "" && (rule.AllChannels || rule.ChannelID == nc.ch.ID || (rule.TvgID != "" && strings.EqualFold(rule.TvgID, nc.ch.TvgID))) {
				scope[i] = append(scope[i], nc)
				wanted[nc.ch.TvgID] = true
			}
		}
	}
	ids := make([]string, 0, len(wanted))
	for id := range wanted {
		ids = append(ids, id)
	}
	sched := s.schedule(p, ids, now, now.Add(seriesTimerImageAhead))
	offset := s.epgOffset(p)
	found := make(map[int]seriesTimerImage, len(missing))
	for _, i := range missing {
		var best *models.EPGProgram
		var bestChannel numberedChannel
		for _, nc := range scope[i] {
			progs := sched[nc.ch.TvgID]
			for j := range progs {
				prog := &progs[j]
				if !ruleCovers(&rules[i], prog.Title, nc.ch) {
					continue
				}
				// An airing with its own picture beats the channel logo;
				// among equals the earliest.
				if best == nil || (prog.Icon != "" && best.Icon == "") || ((prog.Icon != "") == (best.Icon != "") && prog.Start.Before(best.Start)) {
					best, bestChannel = prog, nc
				}
			}
		}
		img := seriesTimerImage{at: now}
		if best != nil {
			item := s.programItem(bestChannel.ch, bestChannel.number, *best, offset)
			if tag := item.ImageTags[dto.ImagePrimary]; tag != "" {
				img.itemID, img.tag = item.ID, tag
			}
		}
		timers[i].ParentPrimaryImageItemID, timers[i].ParentPrimaryImageTag = img.itemID, img.tag
		found[i] = img
	}
	cache.imagesMu.Lock()
	defer cache.imagesMu.Unlock()
	if cache.images == nil || len(cache.images) >= maxSeriesTimerImages {
		cache.images = map[string]seriesTimerImage{}
	}
	for i, img := range found {
		cache.images[seriesTimerImageKey(p.Profile.ID, rules[i])] = img
	}
}
