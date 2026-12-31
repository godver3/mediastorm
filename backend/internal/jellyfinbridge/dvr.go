package jellyfinbridge

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
	"novastream/services/recordings"
)

// Jellyfin's DVR on top of mediastorm recordings, through mediastorm's
// recordings handlers (profile ownership, channel access and padding
// defaults stay theirs):
//
//   - a Timer is a scheduled or running recording (record one programme);
//   - a SeriesTimer is a recording rule (record every airing of a title);
//   - a Recording is a running or finished recording file, played through
//     the shared pipeline as "recording:<id>/<file>" like a local file.
//
// Timer and series timer IDs are the recording and rule UUIDs without
// dashes, so they need no stored mapping.

func (s *Server) dvrEnabled(p *principal) bool {
	return s.dvrAvailable(p.Profile)
}

// dvrAvailable reports whether the profile can record Live TV (kids profiles
// cannot).
func (s *Server) dvrAvailable(profile models.User) bool {
	return s.deps.Handlers.RecordingsList != nil && s.deps.Handlers.RecordingCreateEPG != nil &&
		s.deps.Handlers.LiveChannels != nil && !profile.IsKidsProfile
}

func (s *Server) recordingsOf(ctx context.Context, p *principal) []models.Recording {
	recs, _ := s.fetchRecordings(ctx, p)
	return recs
}

// fetchRecordings is the profile's recordings; false when they could not be
// read.
func (s *Server) fetchRecordings(ctx context.Context, p *principal) ([]models.Recording, bool) {
	if !s.dvrEnabled(p) {
		return nil, false
	}
	// userId narrows an administrator's list to this profile, profileId is
	// what a regular account's request is checked against.
	q := url.Values{"profileId": {p.Profile.ID}, "userId": {p.Profile.ID}}
	var resp struct {
		Recordings []models.Recording `json:"recordings"`
	}
	if _, err := callJSON(s.deps.Handlers.RecordingsList, internalRequest(ctx, p, http.MethodGet, "/api/live/recordings?"+q.Encode(), nil, nil), &resp); err != nil {
		return nil, false
	}
	out := resp.Recordings[:0]
	for _, rec := range resp.Recordings {
		if rec.UserID == p.Profile.ID {
			out = append(out, rec)
		}
	}
	return out, true
}

// rulesOf is the profile's active recording rules, its series timers. Paused
// rules stay out: Jellyfin series timers have no on/off switch, so a paused
// rule would look like it still records. Its parked airings and running
// recordings then show without a series, like a deleted rule's.
func (s *Server) rulesOf(ctx context.Context, p *principal) []models.RecordingRule {
	return activeRules(s.allRulesOf(ctx, p))
}

func activeRules(rules []models.RecordingRule) []models.RecordingRule {
	out := rules[:0]
	for _, rule := range rules {
		if rule.Enabled {
			out = append(out, rule)
		}
	}
	return out
}

// allRulesOf is the profile's recording rules, paused ones included.
func (s *Server) allRulesOf(ctx context.Context, p *principal) []models.RecordingRule {
	rules, _ := s.fetchRules(ctx, p)
	return rules
}

// fetchRules is the profile's recording rules, paused ones included; false
// when they could not be read.
func (s *Server) fetchRules(ctx context.Context, p *principal) ([]models.RecordingRule, bool) {
	if !s.dvrEnabled(p) || s.deps.Handlers.RecordingRules == nil {
		return nil, false
	}
	q := url.Values{"profileId": {p.Profile.ID}}
	var resp struct {
		Rules []models.RecordingRule `json:"rules"`
	}
	if _, err := callJSON(s.deps.Handlers.RecordingRules, internalRequest(ctx, p, http.MethodGet, "/api/live/recording-rules?"+q.Encode(), nil, nil), &resp); err != nil {
		return nil, false
	}
	out := resp.Rules[:0]
	for _, rule := range resp.Rules {
		if rule.UserID == p.Profile.ID {
			out = append(out, rule)
		}
	}
	return out, true
}

// recordingByCompactID finds one of the profile's recordings by timer ID,
// recording UUID or recording item source.
func (s *Server) recordingByCompactID(ctx context.Context, p *principal, id string) (models.Recording, bool) {
	want := compactID(id)
	for _, rec := range s.recordingsOf(ctx, p) {
		if compactID(rec.ID) == want {
			return rec, true
		}
	}
	return models.Recording{}, false
}

func (s *Server) ruleByCompactID(ctx context.Context, p *principal, id string) (models.RecordingRule, bool) {
	want := compactID(id)
	for _, rule := range s.rulesOf(ctx, p) {
		if compactID(rule.ID) == want {
			return rule, true
		}
	}
	return models.RecordingRule{}, false
}

func (s *Server) recordingPadding(ctx context.Context, p *principal) (int, int) {
	if s.deps.Handlers.RecordingSettings == nil {
		return 0, 0
	}
	var settings models.RecordingSettings
	q := url.Values{"profileId": {p.Profile.ID}}
	if _, err := callJSON(s.deps.Handlers.RecordingSettings, internalRequest(ctx, p, http.MethodGet, "/api/live/recording-settings?"+q.Encode(), nil, nil), &settings); err != nil {
		return 0, 0
	}
	before, after := 0, 0
	if settings.PaddingBeforeSeconds != nil {
		before = *settings.PaddingBeforeSeconds
	}
	if settings.PaddingAfterSeconds != nil {
		after = *settings.PaddingAfterSeconds
	}
	return before, after
}

// serverDefaultKeep is the server's default keep, which rules created
// without a keep of their own follow (keep all when it cannot be read).
func (s *Server) serverDefaultKeep(ctx context.Context, p *principal) models.RecordingKeep {
	all := models.RecordingKeep{Mode: models.RecordingKeepAll}
	if s.deps.Handlers.RecordingStorage == nil {
		return all
	}
	var storage models.RecordingStorage
	q := url.Values{"profileId": {p.Profile.ID}}
	if _, err := callJSON(s.deps.Handlers.RecordingStorage, internalRequest(ctx, p, http.MethodGet, "/api/live/recording-storage?"+q.Encode(), nil, nil), &storage); err != nil {
		return all
	}
	return storage.DefaultKeep.Resolve(all)
}

// newRuleKeep is the keep for a series timer a client creates (or resumes):
// the server's default, unless its KeepUpTo differs from what the timer
// defaults reported for that (the client then asked for "the latest N", or
// all for 0).
func newRuleKeep(in timerRequest, serverDefault models.RecordingKeep) models.RecordingKeep {
	if !in.KeepUpTo.set || max(in.KeepUpTo.value, 0) == keepUpTo(serverDefault) {
		return models.RecordingKeep{Mode: models.RecordingKeepDefault}
	}
	return keepFromKeepUpTo(in.KeepUpTo.value)
}

// --- DTOs ------------------------------------------------------------------

// timerInfo is Jellyfin's TimerInfoDto; the series fields make it the
// SeriesTimerInfoDto too (GET /LiveTv/Timers/Defaults returns that shape,
// and clients post it back to either endpoint).
type timerInfo struct {
	ID                     string           `json:"Id"`
	Type                   string           `json:"Type,omitempty"`
	ServerID               string           `json:"ServerId"`
	ChannelID              string           `json:"ChannelId,omitempty"`
	ChannelName            string           `json:"ChannelName,omitempty"`
	ChannelPrimaryImageTag string           `json:"ChannelPrimaryImageTag,omitempty"`
	ProgramID              string           `json:"ProgramId,omitempty"`
	Name                   string           `json:"Name"`
	Overview               string           `json:"Overview,omitempty"`
	StartDate              *time.Time       `json:"StartDate,omitempty"`
	EndDate                *time.Time       `json:"EndDate,omitempty"`
	ServiceName            string           `json:"ServiceName"`
	Priority               int              `json:"Priority"`
	PrePaddingSeconds      int              `json:"PrePaddingSeconds"`
	PostPaddingSeconds     int              `json:"PostPaddingSeconds"`
	IsPrePaddingRequired   bool             `json:"IsPrePaddingRequired"`
	IsPostPaddingRequired  bool             `json:"IsPostPaddingRequired"`
	KeepUntil              string           `json:"KeepUntil"`
	Status                 string           `json:"Status,omitempty"`
	SeriesTimerID          string           `json:"SeriesTimerId,omitempty"`
	RunTimeTicks           *int64           `json:"RunTimeTicks,omitempty"`
	ProgramInfo            *dto.BaseItemDto `json:"ProgramInfo,omitempty"`
	// Series timer fields.
	RecordAnyTime         *bool    `json:"RecordAnyTime,omitempty"`
	RecordAnyChannel      *bool    `json:"RecordAnyChannel,omitempty"`
	RecordNewOnly         *bool    `json:"RecordNewOnly,omitempty"`
	SkipEpisodesInLibrary *bool    `json:"SkipEpisodesInLibrary,omitempty"`
	KeepUpTo              *int     `json:"KeepUpTo,omitempty"`
	Days                  []string `json:"Days,omitempty"`
	DayPattern            string   `json:"DayPattern,omitempty"`
	// A series timer's picture: an upcoming airing's (dvr_series.go).
	ParentPrimaryImageItemID string `json:"ParentPrimaryImageItemId,omitempty"`
	ParentPrimaryImageTag    string `json:"ParentPrimaryImageTag,omitempty"`
}

var allDays = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

func timerStatus(st models.RecordingStatus) string {
	switch st {
	case models.RecordingStatusPending:
		return "New"
	case models.RecordingStatusStarting, models.RecordingStatusRunning:
		return "InProgress"
	case models.RecordingStatusCompleted:
		return "Completed"
	case models.RecordingStatusCancelled:
		return "Cancelled"
	}
	return "Error"
}

func scheduled(rec models.Recording) bool {
	switch rec.Status {
	case models.RecordingStatusPending, models.RecordingStatusStarting, models.RecordingStatusRunning:
		return true
	}
	return false
}

// channelOf finds the live channel a recording or rule is on. A provider may
// give a channel a new ID: then its guide ID finds it, as in the recorder.
func (s *Server) channelOf(ctx context.Context, p *principal, channelID, tvgID string) (liveChannel, bool) {
	channels := s.liveChannels(ctx, p)
	for _, ch := range channels {
		if channelID != "" && ch.ID == channelID {
			return ch, true
		}
	}
	for _, ch := range channels {
		if tvgID != "" && strings.EqualFold(ch.TvgID, tvgID) {
			return ch, true
		}
	}
	return liveChannel{}, false
}

func (s *Server) timerFor(ctx context.Context, p *principal, rec models.Recording, rules []models.RecordingRule) timerInfo {
	start, end := rec.StartAt.UTC(), rec.EndAt.UTC()
	t := timerInfo{
		ID: compactID(rec.ID), Type: "Timer", ServerID: s.serverID, ChannelName: rec.ChannelName,
		Name: rec.Title, Overview: rec.Description, StartDate: &start, EndDate: &end, ServiceName: "mediastorm",
		PrePaddingSeconds: rec.PaddingBeforeSeconds, PostPaddingSeconds: rec.PaddingAfterSeconds,
		KeepUntil: keepUntil(recordingKeep(rec)), Status: timerStatus(rec.Status), SeriesTimerID: liveRuleID(rec.RuleID, rules),
		RunTimeTicks: int64Ptr(secondsToTicks(end.Sub(start).Seconds())),
	}
	if ch, ok := s.channelOf(ctx, p, rec.ChannelID, rec.TvgID); ok {
		t.ChannelID = s.channelGUID(ch)
		if ch.Logo != "" {
			t.ChannelPrimaryImageTag = imageTag(ch.Logo)
		}
		// The programme it records, when the guide has it.
		stored := rec.StartAt.Add(-s.epgOffset(p))
		ref := itemRef{Kind: refProgram, Source: ch.ID + "@" + strconv.FormatInt(stored.Unix(), 10)}
		if prog, ok := s.programByRef(ctx, p, ref); ok {
			t.ProgramID = prog.ID
			t.ProgramInfo = &prog
		}
	}
	return t
}

func (s *Server) seriesTimerFor(ctx context.Context, p *principal, rule models.RecordingRule) timerInfo {
	t := timerInfo{
		ID: compactID(rule.ID), Type: "SeriesTimer", ServerID: s.serverID, Name: seriesTimerName(rule), ServiceName: "mediastorm",
		ChannelName: rule.ChannelName, PrePaddingSeconds: rule.PaddingBeforeSeconds, PostPaddingSeconds: rule.PaddingAfterSeconds,
		KeepUntil: keepUntil(ruleKeep(rule)), RecordAnyTime: boolPtr(true), RecordAnyChannel: boolPtr(rule.AllChannels),
		RecordNewOnly: boolPtr(rule.NewOnly), SkipEpisodesInLibrary: boolPtr(false), KeepUpTo: intPtr(keepUpTo(ruleKeep(rule))),
		Days: allDays, DayPattern: "Daily",
	}
	if !rule.AllChannels {
		if ch, ok := s.channelOf(ctx, p, rule.ChannelID, rule.TvgID); ok {
			t.ChannelID = s.channelGUID(ch)
			t.ChannelName = ch.Name
		}
	}
	return t
}

// ruleMatches tells whether a rule will record an airing, matching titles
// exactly like the recordings service. A "new airings only" rule depends on
// guide flags the programme item does not carry: its airings are marked
// through the recordings it schedules instead.
func ruleMatches(rule models.RecordingRule, title string, ch liveChannel) bool {
	if !rule.Enabled || rule.NewOnly {
		return false
	}
	if !rule.AllChannels && rule.ChannelID != ch.ID && (rule.TvgID == "" || !strings.EqualFold(rule.TvgID, ch.TvgID)) {
		return false
	}
	return recordings.RuleMatchesTitle(rule, title)
}

// liveRuleID is a recording's rule as a series timer ID, while that rule
// still exists (a running recording keeps the ID of a deleted rule).
func liveRuleID(ruleID string, rules []models.RecordingRule) string {
	for _, rule := range rules {
		if ruleID != "" && rule.ID == ruleID {
			return compactID(ruleID)
		}
	}
	return ""
}

// clampPadding bounds client-sent padding like the recording settings do
// (0 to 1 hour), so padding cannot stretch a recording by days (an explicit
// start and end are bounded by maxTimerDuration).
func clampPadding(seconds int) int {
	return max(0, min(seconds, maxRecordingPadding))
}

const maxRecordingPadding = 3600

// maxTimerDuration bounds a timer posted with its own start and end (no
// programme), like the longest programmes in a guide.
const maxTimerDuration = 24 * time.Hour

// withTimers marks programmes that will be recorded: TimerId and Status for
// a scheduled recording of that airing, SeriesTimerId for a matching rule. A
// caller with timersOwnRule hears only of the rule that made the recording.
func (s *Server) withTimers(ctx context.Context, p *principal, items []dto.BaseItemDto) {
	hasProgram := false
	for _, it := range items {
		hasProgram = hasProgram || it.Type == dto.KindProgram
	}
	if !hasProgram || !s.dvrEnabled(p) {
		return
	}
	recs, rules := s.recordingsOf(ctx, p), s.rulesOf(ctx, p)
	if len(recs) == 0 && len(rules) == 0 {
		return
	}
	channels := map[string]liveChannel{}
	for _, ch := range s.liveChannels(ctx, p) {
		channels[ch.ID] = ch
	}
	on := map[string]string{} // recording -> the channel it is on now
	for _, rec := range recs {
		if scheduled(rec) {
			ch, _ := s.channelOf(ctx, p, rec.ChannelID, rec.TvgID)
			on[rec.ID] = firstNonEmpty(ch.ID, rec.ChannelID)
		}
	}
	for i := range items {
		it := &items[i]
		ref, ok := s.ids.get(it.ID)
		if it.Type != dto.KindProgram || !ok || it.StartDate == nil {
			continue
		}
		ch := channels[ref.Ctx.Extra]
		for _, rec := range recs {
			if scheduled(rec) && on[rec.ID] == ch.ID && absDuration(rec.StartAt.Sub(*it.StartDate)) < 2*time.Minute {
				it.TimerID = compactID(rec.ID)
				it.SeriesTimerID = liveRuleID(rec.RuleID, rules)
				// jellyfin-web counts a programme as recorded only with the
				// timer's status; without it the button offers to record again.
				it.Status = timerStatus(rec.Status)
			}
		}
		for _, rule := range rules {
			if it.SeriesTimerID == "" && (it.TimerID == "" || !p.timersOwnRule) && ruleMatches(rule, it.Name, ch) {
				it.SeriesTimerID = compactID(rule.ID)
			}
		}
	}
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// --- recordings as items ---------------------------------------------------

// playable reports whether a recording has a file to play: finished,
// running, or stopped early with something written.
func playable(rec models.Recording) bool {
	switch rec.Status {
	case models.RecordingStatusCompleted, models.RecordingStatusRunning:
		return rec.OutputPath != ""
	case models.RecordingStatusCancelled, models.RecordingStatusFailed:
		return rec.OutputPath != "" && rec.OutputSizeBytes > 0
	}
	return false
}

func (s *Server) recordingItem(ctx context.Context, p *principal, rec models.Recording) dto.BaseItemDto {
	start, end := rec.StartAt.UTC(), rec.EndAt.UTC()
	if rec.ActualStartAt != nil {
		start = rec.ActualStartAt.UTC()
	}
	if rec.ActualEndAt != nil {
		end = rec.ActualEndAt.UTC()
	}
	ch, hasChannel := s.channelOf(ctx, p, rec.ChannelID, rec.TvgID)
	image, tag := s.recordingImage(rec)
	if image == "" {
		image, tag = ch.Logo, imageTag(ch.Logo)
	}
	id := s.ids.putTrusted(refRecording, rec.ID, refContext{Name: rec.Title, ProfileID: p.Profile.ID, Poster: image, Thumb: image})
	created := rec.CreatedAt.UTC()
	item := dto.BaseItemDto{
		Name: rec.Title, ServerID: s.serverID, ID: id, Type: dto.KindVideo, Overview: rec.Description,
		ChannelName: rec.ChannelName, StartDate: &start, EndDate: &end, DateCreated: &created,
		IsFolder: boolPtr(false), MediaType: dto.MediaTypeVideo, LocationType: dto.LocationFileSystem,
		RunTimeTicks: int64Ptr(secondsToTicks(end.Sub(start).Seconds())), PlayAccess: "Full",
		CanDelete: boolPtr(true), SortName: sortName(rec.Title),
		UserData: &dto.UserItemData{Key: "recording:" + rec.ID, ItemID: id, Played: rec.WatchedAt != nil, LastPlayedDate: rec.LastPlayedAt},
		Status:   map[bool]string{true: "InProgress", false: "Completed"}[scheduled(rec)],
	}
	if scheduled(rec) {
		// A timer only while it records: jellyfin-web marks every item with a
		// TimerId with the red recording dot, and Jellyfin's finished
		// recordings have none.
		item.TimerID = compactID(rec.ID)
	}
	applyRecordingGuide(&item, rec)
	s.withRecordingResume(p, &item, rec)
	if source, ok := recordingSource(id, rec, item.RunTimeTicks); ok {
		item.MediaSources = []dto.MediaSourceInfo{source}
	}
	if image != "" {
		item.ImageTags = map[string]string{dto.ImagePrimary: tag}
		if image != ch.Logo {
			// A programme image or a still: a landscape picture.
			item.ImageTags[dto.ImageThumb] = tag
			item.PrimaryImageAspectRatio = floatPtr(16.0 / 9.0)
		}
	}
	if hasChannel {
		item.ChannelID = s.channelGUID(ch)
		if ch.Logo != "" {
			item.ChannelPrimaryImageTag = imageTag(ch.Logo)
		}
	}
	return item
}

func (s *Server) recordingByRef(ctx context.Context, p *principal, ref itemRef) (dto.BaseItemDto, bool) {
	if ref.Ctx.ProfileID != p.Profile.ID {
		return dto.BaseItemDto{}, false
	}
	rec, ok := s.recordingByCompactID(ctx, p, ref.Source)
	if !ok {
		return dto.BaseItemDto{}, false
	}
	return s.recordingItem(ctx, p, rec), true
}

// recordingStreamPath is the streaming path the recordings provider serves
// (see recordings.BuildStreamPath).
func recordingStreamPath(rec models.Recording) string {
	name := filepath.Base(strings.TrimSpace(rec.OutputPath))
	if name == "" || name == "." {
		name = "recording.ts"
	}
	return "recording:" + rec.ID + "/" + name
}
