package jellyfinbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/services/playback"
)

func (s *Server) recordingPlaybackInfo(w http.ResponseWriter, r *http.Request, p *principal, itemID string, ref itemRef, req playbackInfoRequest) {
	rec, ok := s.recordingByCompactID(r.Context(), p, ref.Source)
	if !ok || ref.Ctx.ProfileID != p.Profile.ID || !playable(rec) {
		writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{}, ErrorCode: "NoCompatibleStream"})
		return
	}
	duration := 0.0
	// Finished (also stopped early or failed with a file): its real length.
	// A running recording grows; it has none yet.
	if rec.Status != models.RecordingStatusRunning && rec.ActualStartAt != nil && rec.ActualEndAt != nil {
		duration = rec.ActualEndAt.Sub(*rec.ActualStartAt).Seconds()
	}
	status := &playback.PrequeueStatusResponse{
		Status: playback.PrequeueStatusReady, StreamPath: recordingStreamPath(rec), DisplayName: rec.Title,
		Duration: duration, SelectedAudioTrack: -1, SelectedSubtitleTrack: -1,
	}
	if source, ok := recordingSource(itemID, rec, nil); ok && source.Size != nil {
		status.FileSize = *source.Size // the player's stats show it
	}
	sess := &playSession{
		ID: randomHex(16), MediaSourceID: s.mediaSourceID(p.Profile.ID, p.Client.DeviceID, itemID), ItemID: itemID,
		ProfileID: p.Profile.ID, DeviceID: p.Client.DeviceID, Ref: ref, owner: p, status: status, duration: duration,
		hls: map[string]string{}, hlsFiles: map[string]string{}, hlsOwners: map[string]bool{},
	}
	s.plays.add(sess)
	source := s.vodMediaSource(r, p, sess, status, req)
	if s.deps.RecordingCommercials != nil && len(s.deps.RecordingCommercials(rec.OutputPath)) > 0 {
		source.HasSegments = true // jellyfin-web asks for segments only then
	}
	if rec.Status == models.RecordingStatusRunning {
		// The file is still being written: played directly it ends where
		// the recording is now. HLS follows it as it grows.
		source.SupportsDirectPlay, source.SupportsDirectStream = false, false
		// Its length is not known yet: what a probe of the partial file
		// says would fix the client's seek bar at that length. Without one,
		// jellyfin-web takes the player's duration, which grows with the
		// EVENT playlist.
		source.RunTimeTicks = nil
		// Progress reports must not measure against it either.
		sess.mu.Lock()
		sess.duration = 0
		sess.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{source}, PlaySessionID: sess.ID})
}

// recordingItems lists the profile's playable recordings (finished and
// running) as items, newest first like Jellyfin's recordings view. keep, when
// set, narrows them.
func (s *Server) recordingItems(ctx context.Context, p *principal, keep func(models.Recording, dto.BaseItemDto) bool) []dto.BaseItemDto {
	return s.itemsOf(ctx, p, s.recordingsOf(ctx, p), keep)
}

func (s *Server) itemsOf(ctx context.Context, p *principal, recs []models.Recording, keep func(models.Recording, dto.BaseItemDto) bool) []dto.BaseItemDto {
	var items []dto.BaseItemDto
	for _, rec := range recs {
		if !playable(rec) {
			continue
		}
		item := s.recordingItem(ctx, p, rec)
		if keep != nil && !keep(rec, item) {
			continue
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool { return timeOf(items[i].StartDate).After(timeOf(items[j].StartDate)) })
	return items
}

// --- endpoints ---------------------------------------------------------------

// listedRecordings is the profile's recordings for a list: empty for a profile
// that cannot record. A failed read is answered as an error, since an empty
// list would say that everything is gone.
func (s *Server) listedRecordings(w http.ResponseWriter, r *http.Request, p *principal) (recs []models.Recording, ok bool) {
	if !s.dvrEnabled(p) {
		return nil, true
	}
	if recs, ok = s.fetchRecordings(r.Context(), p); !ok {
		writeError(w, http.StatusServiceUnavailable, "Recordings could not be read")
	}
	return recs, ok
}

// listedRules is the same for the active rules.
func (s *Server) listedRules(w http.ResponseWriter, r *http.Request, p *principal) (rules []models.RecordingRule, ok bool) {
	if !s.dvrEnabled(p) || s.deps.Handlers.RecordingRules == nil {
		return nil, true
	}
	if rules, ok = s.fetchRules(r.Context(), p); !ok {
		writeError(w, http.StatusServiceUnavailable, "Recording rules could not be read")
	}
	return activeRules(rules), ok
}

func (s *Server) handleRecordings(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	var inProgress *bool
	if v := queryValue(r, "IsInProgress"); v != "" {
		b := strings.EqualFold(v, "true")
		inProgress = &b
	}
	channel := normalizeID(queryValue(r, "ChannelId"))
	filter := recordingFilter(r)
	recs, ok := s.listedRecordings(w, r, p)
	if !ok {
		return
	}
	items := s.itemsOf(r.Context(), p, recs, func(rec models.Recording, item dto.BaseItemDto) bool {
		return (inProgress == nil || *inProgress == scheduled(rec)) && (channel == "" || item.ChannelID == channel) && filter(rec, item)
	})
	q := parseItemQuery(r)
	page := s.page(items, itemQuery{StartIndex: q.StartIndex, Limit: q.Limit})
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleRecording(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	if rec, ok := s.recordingByCompactID(r.Context(), p, pathVar(r, "id")); ok {
		writeJSON(w, http.StatusOK, s.recordingItem(r.Context(), p, rec))
		return
	}
	if ref, ok := s.ids.get(pathVar(r, "id")); ok && ref.Kind == refRecording {
		if item, ok := s.recordingByRef(r.Context(), p, ref); ok {
			writeJSON(w, http.StatusOK, item)
			return
		}
	}
	writeError(w, http.StatusNotFound, "Recording not found")
}

// deleteRecording removes one of the profile's recordings (and its file),
// stopping it first if it is still recording.
func (s *Server) deleteRecording(w http.ResponseWriter, r *http.Request, p *principal, id string) {
	rec, ok := s.recordingByCompactID(r.Context(), p, id)
	if !ok {
		writeError(w, http.StatusNotFound, "Recording not found")
		return
	}
	if scheduled(rec) {
		// Deleting a recording in progress stops it first (as in Jellyfin);
		// mediastorm does not delete active recordings.
		cancel := internalRequest(r.Context(), p, http.MethodPost, "/api/live/recordings/"+url.PathEscape(rec.ID)+"/cancel", nil, map[string]string{"recordingID": rec.ID})
		if code, err := callJSON(s.deps.Handlers.RecordingCancel, cancel, nil); err != nil {
			writeError(w, code, err.Error())
			return
		}
	}
	req := internalRequest(r.Context(), p, http.MethodDelete, "/api/live/recordings/"+url.PathEscape(rec.ID), nil, map[string]string{"recordingID": rec.ID})
	if code, err := callJSON(s.deps.Handlers.RecordingDelete, req, nil); err != nil {
		writeError(w, code, err.Error())
		return
	}
	s.liveStateDelete(p.Profile.ID, liveStateRecording, rec.ID)
	s.kickDVREvents()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeleteRecording(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	id := pathVar(r, "id")
	if ref, ok := s.ids.get(id); ok && ref.Kind == refRecording && ref.Ctx.ProfileID == p.Profile.ID {
		id = ref.Source
	}
	s.deleteRecording(w, r, p, id)
}

func (s *Server) handleTimers(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	channel := normalizeID(queryValue(r, "ChannelId"))
	series := compactID(queryValue(r, "SeriesTimerId"))
	// Jellyfin: active is recording now, scheduled is yet to start.
	active, filterActive := queryBool(r, "IsActive")
	upcoming, filterScheduled := queryBool(r, "IsScheduled")
	timers := []timerInfo{}
	recs, ok := s.listedRecordings(w, r, p)
	if !ok {
		return
	}
	rules, ok := s.listedRules(w, r, p)
	if !ok {
		return
	}
	for _, rec := range recs {
		if !scheduled(rec) {
			continue
		}
		if (filterActive && active != (timerStatus(rec.Status) == "InProgress")) || (filterScheduled && upcoming != (timerStatus(rec.Status) == "New")) {
			continue
		}
		t := s.timerFor(r.Context(), p, rec, rules)
		if (channel != "" && t.ChannelID != channel) || (series != "" && t.SeriesTimerID != series) {
			continue
		}
		timers = append(timers, t)
	}
	sort.SliceStable(timers, func(i, j int) bool { return timeOf(timers[i].StartDate).Before(timeOf(timers[j].StartDate)) })
	writeJSON(w, http.StatusOK, dto.QueryResult[timerInfo]{Items: timers, TotalRecordCount: len(timers)})
}

func (s *Server) handleTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	rec, ok := s.recordingByCompactID(r.Context(), p, pathVar(r, "id"))
	if !ok {
		writeError(w, http.StatusNotFound, "Timer not found")
		return
	}
	writeJSON(w, http.StatusOK, s.timerFor(r.Context(), p, rec, s.rulesOf(r.Context(), p)))
}

// handleTimerDefaults answers GET /LiveTv/Timers/Defaults?programId=: the
// programme with the profile's padding and the server's default keep (what
// a series timer created with these follows), which the record buttons post
// back.
func (s *Server) handleTimerDefaults(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	before, after := s.recordingPadding(r.Context(), p)
	keep := s.serverDefaultKeep(r.Context(), p)
	t := timerInfo{
		ServerID: s.serverID, ServiceName: "mediastorm", PrePaddingSeconds: before, PostPaddingSeconds: after,
		KeepUntil: keepUntil(keep), RecordAnyTime: boolPtr(false), RecordAnyChannel: boolPtr(false),
		RecordNewOnly: boolPtr(false), SkipEpisodesInLibrary: boolPtr(false), KeepUpTo: intPtr(keepUpTo(keep)), Days: allDays, DayPattern: "Daily",
	}
	if id := queryValue(r, "programId"); id != "" {
		ref, ok := s.ids.get(id)
		if !ok || ref.Kind != refProgram {
			writeError(w, http.StatusNotFound, "Program not found")
			return
		}
		prog, ok := s.programByRef(r.Context(), p, ref)
		if !ok {
			writeError(w, http.StatusNotFound, "Program not found")
			return
		}
		t.ProgramID, t.ChannelID, t.ChannelName = prog.ID, prog.ChannelID, prog.ChannelName
		t.Name, t.Overview, t.StartDate, t.EndDate = prog.Name, prog.Overview, prog.StartDate, prog.EndDate
		t.ProgramInfo = &prog
	}
	writeJSON(w, http.StatusOK, t)
}

// timerRequest is what clients post to create a timer or series timer.
type timerRequest struct {
	ProgramID          string     `json:"ProgramId"`
	ChannelID          string     `json:"ChannelId"`
	Name               string     `json:"Name"`
	Overview           string     `json:"Overview"`
	StartDate          *time.Time `json:"StartDate"`
	EndDate            *time.Time `json:"EndDate"`
	PrePaddingSeconds  *int       `json:"PrePaddingSeconds"`
	PostPaddingSeconds *int       `json:"PostPaddingSeconds"`
	RecordAnyChannel   bool       `json:"RecordAnyChannel"`
	RecordNewOnly      *bool      `json:"RecordNewOnly"` // nil: unchanged on edit
	KeepUpTo           lenientInt `json:"KeepUpTo"`      // unset: unchanged on edit
}

// resolveTimer finds the channel and airing a timer request means: its
// programme, or a channel with explicit start and end.
func (s *Server) resolveTimer(ctx context.Context, p *principal, in timerRequest) (liveChannel, dto.BaseItemDto, bool) {
	if ref, ok := s.ids.get(in.ProgramID); ok && ref.Kind == refProgram {
		prog, ok := s.programByRef(ctx, p, ref)
		if !ok {
			return liveChannel{}, dto.BaseItemDto{}, false
		}
		channelSourceID, _, _ := strings.Cut(ref.Source, "@")
		ch, _, ok := s.findChannel(ctx, p, channelSourceID)
		return ch, prog, ok
	}
	ref, ok := s.ids.get(in.ChannelID)
	if !ok || ref.Kind != refChannel || in.StartDate == nil || in.EndDate == nil ||
		!in.EndDate.After(*in.StartDate) || in.EndDate.Sub(*in.StartDate) > maxTimerDuration {
		return liveChannel{}, dto.BaseItemDto{}, false
	}
	ch, _, ok := s.findChannel(ctx, p, ref.Source)
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = ch.Name
	}
	return ch, dto.BaseItemDto{Name: name, Overview: in.Overview, StartDate: in.StartDate, EndDate: in.EndDate}, ok
}

func decodeTimerRequest(w http.ResponseWriter, r *http.Request) (timerRequest, bool) {
	var in timerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid timer")
		return in, false
	}
	return in, true
}

func (s *Server) handleCreateTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	in, ok := decodeTimerRequest(w, r)
	if !ok {
		return
	}
	if !s.dvrEnabled(p) {
		writeError(w, http.StatusForbidden, "Recording is not available")
		return
	}
	ch, prog, ok := s.resolveTimer(r.Context(), p, in)
	if !ok {
		writeError(w, http.StatusNotFound, "Program not found")
		return
	}
	payload := map[string]any{
		"profileId": p.Profile.ID, "channelId": ch.ID, "tvgId": ch.TvgID, "channelName": ch.Name,
		"title": prog.Name, "description": prog.Overview, "sourceUrl": ch.URL,
		"start": prog.StartDate.UTC().Format(time.RFC3339), "stop": prog.EndDate.UTC().Format(time.RFC3339),
	}
	if in.PrePaddingSeconds != nil {
		payload["paddingBeforeSeconds"] = clampPadding(*in.PrePaddingSeconds)
	}
	if in.PostPaddingSeconds != nil {
		payload["paddingAfterSeconds"] = clampPadding(*in.PostPaddingSeconds)
	}
	body, _ := json.Marshal(payload)
	if code, err := callJSON(s.deps.Handlers.RecordingCreateEPG, internalRequest(r.Context(), p, http.MethodPost, "/api/live/recordings/epg", body, nil), nil); err != nil {
		writeError(w, code, err.Error())
		return
	}
	s.kickDVREvents()
	w.WriteHeader(http.StatusNoContent)
}

// handleCancelTimer cancels a scheduled recording, or stops a running one
// (what it wrote stays as a recording).
func (s *Server) handleCancelTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	rec, ok := s.recordingByCompactID(r.Context(), p, pathVar(r, "id"))
	if !ok {
		writeError(w, http.StatusNotFound, "Timer not found")
		return
	}
	req := internalRequest(r.Context(), p, http.MethodPost, "/api/live/recordings/"+url.PathEscape(rec.ID)+"/cancel", nil, map[string]string{"recordingID": rec.ID})
	if code, err := callJSON(s.deps.Handlers.RecordingCancel, req, nil); err != nil {
		writeError(w, code, err.Error())
		return
	}
	s.kickDVREvents()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleSeriesTimers(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	timers := []timerInfo{}
	rules, ok := s.listedRules(w, r, p)
	if !ok {
		return
	}
	for _, rule := range rules {
		timers = append(timers, s.seriesTimerFor(r.Context(), p, rule))
	}
	s.withSeriesTimerImages(r.Context(), p, timers, rules)
	writeJSON(w, http.StatusOK, dto.QueryResult[timerInfo]{Items: timers, TotalRecordCount: len(timers)})
}

func (s *Server) handleSeriesTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	rule, ok := s.ruleByCompactID(r.Context(), p, pathVar(r, "id"))
	if !ok {
		writeError(w, http.StatusNotFound, "Series timer not found")
		return
	}
	timers := []timerInfo{s.seriesTimerFor(r.Context(), p, rule)}
	s.withSeriesTimerImages(r.Context(), p, timers, []models.RecordingRule{rule})
	writeJSON(w, http.StatusOK, timers[0])
}

// handleCreateSeriesTimer records every airing of the programme's title, on
// its channel or on any channel.
func (s *Server) handleCreateSeriesTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	in, ok := decodeTimerRequest(w, r)
	if !ok {
		return
	}
	if !s.dvrEnabled(p) || s.deps.Handlers.RecordingRuleCreate == nil {
		writeError(w, http.StatusForbidden, "Recording is not available")
		return
	}
	ch, prog, ok := s.resolveTimer(r.Context(), p, in)
	title := strings.TrimSpace(firstNonEmpty(prog.Name, in.Name))
	if (!ok && !in.RecordAnyChannel) || title == "" {
		writeError(w, http.StatusNotFound, "Program not found")
		return
	}
	if s.resumePausedSeriesTimer(w, r, p, in, ch, title) {
		return
	}
	payload := map[string]any{"profileId": p.Profile.ID, "newOnly": in.RecordNewOnly != nil && *in.RecordNewOnly}
	if in.RecordAnyChannel {
		pattern := anyChannelTitlePattern(title)
		if pattern == "" {
			writeError(w, http.StatusBadRequest, "This title cannot be recorded on all channels")
			return
		}
		payload["matchType"], payload["pattern"], payload["allChannels"] = models.RecordingRuleMatchRegex, pattern, true
	} else {
		payload["matchType"], payload["pattern"], payload["allChannels"] = models.RecordingRuleMatchTitle, title, false
		payload["channelId"], payload["tvgId"], payload["channelName"] = ch.ID, ch.TvgID, ch.Name
	}
	// The KeepUpTo the timer defaults reported (or none) follows the
	// server's default keep; another value is a keep of the rule's own.
	payload["keep"] = newRuleKeep(in, s.serverDefaultKeep(r.Context(), p))
	if in.PrePaddingSeconds != nil {
		payload["paddingBeforeSeconds"] = clampPadding(*in.PrePaddingSeconds)
	}
	if in.PostPaddingSeconds != nil {
		payload["paddingAfterSeconds"] = clampPadding(*in.PostPaddingSeconds)
	}
	body, _ := json.Marshal(payload)
	if code, err := callJSON(s.deps.Handlers.RecordingRuleCreate, internalRequest(r.Context(), p, http.MethodPost, "/api/live/recording-rules", body, nil), nil); err != nil {
		writeError(w, code, err.Error())
		return
	}
	s.kickDVREvents()
	w.WriteHeader(http.StatusNoContent)
}

// resumePausedSeriesTimer answers "Record series" for a programme a paused
// rule already covers. The paused rule is hidden from the client, and
// creating another one would fail as a duplicate (or only flip the paused
// rule's "new episodes only"), so the paused rule is switched back on with
// the client's settings instead. It reports whether it answered.
func (s *Server) resumePausedSeriesTimer(w http.ResponseWriter, r *http.Request, p *principal, in timerRequest, ch liveChannel, title string) bool {
	if s.deps.Handlers.RecordingRuleUpdate == nil {
		return false
	}
	for _, rule := range s.allRulesOf(r.Context(), p) {
		if !pausedRuleCovers(rule, in.RecordAnyChannel, ch, title) {
			continue
		}
		enabled, newOnly := true, in.RecordNewOnly != nil && *in.RecordNewOnly
		update := ruleUpdate(p, in, rule)
		update.Enabled, update.NewOnly = &enabled, &newOnly
		// The client posts the timer defaults, as for a new rule, and its
		// KeepUpTo says the keep as it would for one.
		update.Keep = nil
		if keep := newRuleKeep(in, s.serverDefaultKeep(r.Context(), p)); keep != rule.Keep.RuleKeep() {
			update.Keep = &keep
		}
		// Padding the client leaves out gets the profile's defaults, as a
		// newly created rule would, not the paused rule's old values.
		if update.PaddingBeforeSeconds == nil || update.PaddingAfterSeconds == nil {
			before, after := s.recordingPadding(r.Context(), p)
			if update.PaddingBeforeSeconds == nil {
				update.PaddingBeforeSeconds = &before
			}
			if update.PaddingAfterSeconds == nil {
				update.PaddingAfterSeconds = &after
			}
		}
		body, _ := json.Marshal(update)
		req := internalRequest(r.Context(), p, http.MethodPut, "/api/live/recording-rules/"+url.PathEscape(rule.ID), body, map[string]string{"ruleID": rule.ID})
		if code, err := callJSON(s.deps.Handlers.RecordingRuleUpdate, req, nil); err != nil {
			writeError(w, code, err.Error())
			return true
		}
		s.kickDVREvents()
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	return false
}

func (s *Server) handleCancelSeriesTimer(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	rule, ok := s.ruleByCompactID(r.Context(), p, pathVar(r, "id"))
	if !ok || s.deps.Handlers.RecordingRuleDelete == nil {
		writeError(w, http.StatusNotFound, "Series timer not found")
		return
	}
	q := url.Values{"profileId": {p.Profile.ID}}
	req := internalRequest(r.Context(), p, http.MethodDelete, "/api/live/recording-rules/"+url.PathEscape(rule.ID)+"?"+q.Encode(), nil, map[string]string{"ruleID": rule.ID})
	if code, err := callJSON(s.deps.Handlers.RecordingRuleDelete, req, nil); err != nil {
		writeError(w, code, err.Error())
		return
	}
	s.kickDVREvents()
	w.WriteHeader(http.StatusNoContent)
}
