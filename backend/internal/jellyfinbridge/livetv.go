package jellyfinbridge

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// liveChannel mirrors the fields of handlers.LiveChannel the bridge uses.
type liveChannel struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Logo       string `json:"logo"`
	Group      string `json:"group"`
	TvgID      string `json:"tvgId"`
	SourceID   string `json:"sourceId"`
	PlaybackID string `json:"playbackId"`
	// Number is the source's channel number (tvg-chno), when it has one.
	Number string `json:"number"`
	// Catchup is set when the provider replays past programmes.
	Catchup *liveCatchup `json:"catchup"`
	// archive marks a copy of the channel whose URL replays a past
	// programme (livetv_catchup.go).
	archive bool
}

type liveChannelsResponse struct {
	Channels []liveChannel `json:"channels"`
}

// channelCache keeps each profile's channel list briefly; fetching it can hit
// remote playlists.
type channelCache struct {
	mu      sync.Mutex
	entries map[string]channelCacheEntry
}

type channelCacheEntry struct {
	at       time.Time
	channels []liveChannel
}

var liveChannelCache = &channelCache{entries: map[string]channelCacheEntry{}}

const channelCacheTTL = 5 * time.Minute

func (s *Server) liveChannels(ctx context.Context, p *principal) []liveChannel {
	if s.deps.Handlers.LiveChannels == nil || p.Profile.IsKidsProfile {
		return nil
	}
	liveChannelCache.mu.Lock()
	if e, ok := liveChannelCache.entries[p.Profile.ID]; ok && time.Since(e.at) < channelCacheTTL {
		liveChannelCache.mu.Unlock()
		return e.channels
	}
	liveChannelCache.mu.Unlock()

	q := url.Values{"profileId": {p.Profile.ID}}
	var resp liveChannelsResponse
	if _, err := callJSON(s.deps.Handlers.LiveChannels, internalRequest(ctx, p, http.MethodGet, "/api/live/channels?"+q.Encode(), nil, nil), &resp); err != nil {
		return nil
	}
	liveChannelCache.mu.Lock()
	liveChannelCache.entries[p.Profile.ID] = channelCacheEntry{at: time.Now(), channels: resp.Channels}
	liveChannelCache.mu.Unlock()
	return resp.Channels
}

func (s *Server) channelGUID(ch liveChannel) string {
	return s.ids.putTrusted(refChannel, ch.ID, refContext{Name: ch.Name, Poster: ch.Logo, Extra: ch.TvgID})
}

func (s *Server) channelItem(ch liveChannel, number int, current *dto.BaseItemDto) dto.BaseItemDto {
	id := s.channelGUID(ch)
	item := dto.BaseItemDto{
		Name:           ch.Name,
		ServerID:       s.serverID,
		ID:             id,
		Type:           dto.KindTvChannel,
		ChannelType:    "TV",
		IsFolder:       boolPtr(false),
		MediaType:      dto.MediaTypeVideo,
		LocationType:   dto.LocationFileSystem,
		PlayAccess:     "Full",
		SortName:       strings.ToLower(ch.Name),
		Number:         channelNumber(ch, number),
		ChannelNumber:  channelNumber(ch, number),
		UserData:       &dto.UserItemData{Key: "channel:" + ch.ID, ItemID: id},
		CurrentProgram: current,
	}
	if ch.Logo != "" {
		item.ImageTags = map[string]string{dto.ImagePrimary: imageTag(ch.Logo)}
		item.PrimaryImageAspectRatio = floatPtr(logoAspectRatio(ch.Logo))
	}
	return item
}

// channelNumber is a channel's number as clients show it: the source's own
// (tvg-chno), else its position in the profile's lineup.
func channelNumber(ch liveChannel, position int) string {
	if n := strings.TrimSpace(ch.Number); n != "" {
		return n
	}
	return strconv.Itoa(position)
}

// numberedChannels pairs the profile's channels with their lineup positions.
func numberedChannels(channels []liveChannel) []numberedChannel {
	out := make([]numberedChannel, len(channels))
	for i, ch := range channels {
		out[i] = numberedChannel{ch: ch, number: i + 1}
	}
	return out
}

// channelItems lists channels, optionally with their current programme.
func (s *Server) channelItems(ctx context.Context, p *principal, withCurrent bool) []dto.BaseItemDto {
	return s.renderChannels(p, numberedChannels(s.liveChannels(ctx, p)), withCurrent)
}

// renderChannels renders channels as items, optionally with their current
// programme.
func (s *Server) renderChannels(p *principal, list []numberedChannel, withCurrent bool) []dto.BaseItemDto {
	var current map[string][]models.EPGProgram
	offset := s.epgOffset(p)
	if withCurrent {
		channels := make([]liveChannel, len(list))
		for i, nc := range list {
			channels[i] = nc.ch
		}
		now := time.Now()
		current = s.schedule(p, tvgIDs(channels), now.Add(-time.Minute), now.Add(time.Minute))
	}
	favorites := s.favoriteChannels(p)
	out := make([]dto.BaseItemDto, 0, len(list))
	for _, nc := range list {
		var cur *dto.BaseItemDto
		if progs := current[nc.ch.TvgID]; len(progs) > 0 && nc.ch.TvgID != "" {
			prog := s.programItem(nc.ch, nc.number, progs[0], offset)
			cur = &prog
		}
		item := s.channelItem(nc.ch, nc.number, cur)
		s.withChannelUserData(p, &item, nc.ch, favorites)
		out = append(out, item)
	}
	return out
}

func tvgIDs(channels []liveChannel) []string {
	seen := map[string]bool{}
	ids := make([]string, 0, len(channels))
	for _, ch := range channels {
		if ch.TvgID != "" && !seen[ch.TvgID] {
			seen[ch.TvgID] = true
			ids = append(ids, ch.TvgID)
		}
	}
	return ids
}

// epgOffset is the guide correction configured for the profile (global
// Live.EPG.TimeOffsetMinutes, overridable per profile), as in the main app.
func (s *Server) epgOffset(p *principal) time.Duration {
	if s.deps.EPGTimeOffset == nil {
		return 0
	}
	return s.deps.EPGTimeOffset(p.Profile.ID)
}

// schedule returns programmes overlapping [start, end) in display time. The
// stored guide is searched with the window shifted by -offset; programme
// times are left as stored and shifted when rendered (programItem), so
// programme IDs stay stable whatever the offset.
func (s *Server) schedule(p *principal, ids []string, start, end time.Time) map[string][]models.EPGProgram {
	if s.deps.EPG == nil || len(ids) == 0 {
		return nil
	}
	offset := s.epgOffset(p)
	return s.cleanSchedule(ids, start.Add(-offset), end.Add(-offset))
}

// scheduleMargin widens a schedule read so that a duplicate just outside the
// requested window is seen too: every request, whatever its window, then
// keeps the same entry of a pair.
const scheduleMargin = 3 * time.Hour

// cleanSchedule reads the stored schedule for [start, end) without duplicate
// or overlapping entries (see dedupePrograms).
func (s *Server) cleanSchedule(ids []string, start, end time.Time) map[string][]models.EPGProgram {
	sched := s.deps.EPG.GetScheduleMultiple(ids, start.Add(-scheduleMargin), end.Add(scheduleMargin))
	for id, progs := range sched {
		progs = dedupePrograms(progs)
		kept := progs[:0]
		for _, prog := range progs {
			if prog.Stop.After(start) && prog.Start.Before(end) {
				kept = append(kept, prog)
			}
		}
		sched[id] = kept
	}
	return sched
}

// dedupePrograms turns a channel's programmes into one timeline. Some XMLTV
// guides merge sources and list a programme twice: at the same time, or a
// minute or two apart with a slightly different title. A programme's ID is
// its channel and start, and jellyfin-web stacks overlapping programmes in
// one guide cell, so:
//   - two programmes starting together, or overlapping by more than half of
//     the shorter one, cannot both air; the more complete entry stays (see
//     programDetail);
//   - a smaller overlap with the next programme (the sources disagree on a
//     minute) ends the earlier one where the next starts.
func dedupePrograms(progs []models.EPGProgram) []models.EPGProgram {
	if len(progs) < 2 {
		return progs
	}
	sorted := progs // guides list programmes in order: copied only to sort
	if !sort.SliceIsSorted(progs, func(i, j int) bool { return progs[i].Start.Before(progs[j].Start) }) {
		sorted = append([]models.EPGProgram(nil), progs...)
		sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Start.Before(sorted[j].Start) })
	}
	out := make([]models.EPGProgram, 0, len(sorted))
	for _, prog := range sorted {
		if n := len(out); n > 0 {
			last := &out[n-1]
			overlap := minTime(last.Stop, prog.Stop).Sub(maxTime(last.Start, prog.Start))
			shorter := min(last.Stop.Sub(last.Start), prog.Stop.Sub(prog.Start))
			if prog.Start.Equal(last.Start) || (overlap > 0 && 2*overlap > shorter) {
				if programDetail(prog) > programDetail(*last) {
					*last = prog
				}
				continue
			}
			if overlap > 0 && prog.Start.After(last.Start) {
				last.Stop = prog.Start
			}
		}
		out = append(out, prog)
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// programDetail ranks duplicate entries: an episode number first, then the
// longer description, then categories and artwork.
func programDetail(prog models.EPGProgram) int {
	score := len(prog.Description) + 10*len(prog.Categories)
	if prog.Icon != "" {
		score += 10
	}
	if prog.Episode != "" {
		score += 1 << 20
	}
	if prog.SubTitle != "" {
		score += 1 << 19
	}
	return score
}

// programItem renders a stored programme; offset shifts it into display time.
func (s *Server) programItem(ch liveChannel, number int, prog models.EPGProgram, offset time.Duration) dto.BaseItemDto {
	channelID := s.channelGUID(ch)
	source := ch.ID + "@" + strconv.FormatInt(prog.Start.Unix(), 10)
	id := s.ids.put(refProgram, source, refContext{Name: prog.Title, Poster: firstNonEmpty(prog.Icon, ch.Logo), Extra: ch.ID})
	start, end := prog.Start.Add(offset).UTC(), prog.Stop.Add(offset).UTC()
	item := dto.BaseItemDto{
		Name:           prog.Title,
		ServerID:       s.serverID,
		ID:             id,
		Type:           dto.KindProgram,
		Overview:       prog.Description,
		ChannelID:      channelID,
		ChannelName:    ch.Name,
		ChannelNumber:  channelNumber(ch, number),
		ParentID:       channelID,
		StartDate:      &start,
		EndDate:        &end,
		IsFolder:       boolPtr(false),
		MediaType:      dto.MediaTypeVideo,
		LocationType:   dto.LocationFileSystem,
		Genres:         prog.Categories,
		OfficialRating: prog.Rating,
		RunTimeTicks:   int64Ptr(secondsToTicks(end.Sub(start).Seconds())),
		EpisodeTitle:   firstNonEmpty(prog.SubTitle, prog.Episode),
		PlayAccess:     "Full",
		UserData:       &dto.UserItemData{Key: "program:" + source, ItemID: id},
	}
	setEpisodeNumbers(&item, prog.Episode)
	if prog.Year > 0 {
		item.ProductionYear = intPtr(prog.Year)
	}
	kind := classifyProgram(prog)
	item.IsMovie = boolPtr(kind.movie)
	item.IsSports = boolPtr(kind.sports)
	item.IsNews = boolPtr(kind.news)
	item.IsKids = boolPtr(kind.kids)
	item.IsSeries = boolPtr(kind.series)
	// The guide's airing flags as Jellyfin's XMLTV import reads them:
	// jellyfin-web marks a series airing "New" unless it is a repeat.
	item.IsRepeat = boolPtr(prog.PreviouslyShown && !prog.NewTag)
	item.IsPremiere = boolPtr(prog.Premiere)
	item.IsLive = boolPtr(prog.Live)
	if logo := firstNonEmpty(prog.Icon, ch.Logo); logo != "" {
		item.ImageTags = map[string]string{dto.ImagePrimary: imageTag(logo)}
	}
	if ch.Logo != "" {
		item.ChannelPrimaryImageTag = imageTag(ch.Logo)
	}
	return item
}

func (s *Server) findChannel(ctx context.Context, p *principal, channelSourceID string) (liveChannel, int, bool) {
	for i, ch := range s.liveChannels(ctx, p) {
		if ch.ID == channelSourceID {
			return ch, i + 1, true
		}
	}
	return liveChannel{}, 0, false
}

func (s *Server) channelByRef(ctx context.Context, p *principal, ref itemRef) (dto.BaseItemDto, bool) {
	ch, number, ok := s.findChannel(ctx, p, ref.Source)
	if !ok {
		return dto.BaseItemDto{}, false
	}
	var cur *dto.BaseItemDto
	if ch.TvgID != "" {
		now := time.Now()
		if progs := s.schedule(p, []string{ch.TvgID}, now.Add(-time.Minute), now.Add(time.Minute))[ch.TvgID]; len(progs) > 0 {
			prog := s.programItem(ch, number, progs[0], s.epgOffset(p))
			cur = &prog
		}
	}
	item := s.channelItem(ch, number, cur)
	s.withChannelUserData(p, &item, ch, s.favoriteChannels(p))
	return item, true
}

func (s *Server) programByRef(ctx context.Context, p *principal, ref itemRef) (dto.BaseItemDto, bool) {
	channelSourceID, startUnix, _ := strings.Cut(ref.Source, "@")
	ch, number, ok := s.findChannel(ctx, p, channelSourceID)
	if !ok || s.deps.EPG == nil {
		return dto.BaseItemDto{}, false
	}
	unix, _ := strconv.ParseInt(startUnix, 10, 64)
	at := time.Unix(unix, 0) // stored (unshifted) start
	for _, prog := range s.cleanSchedule([]string{ch.TvgID}, at.Add(-time.Second), at.Add(time.Second))[ch.TvgID] {
		if prog.Start.Unix() == unix {
			return s.programItem(ch, number, prog, s.epgOffset(p)), true
		}
	}
	return dto.BaseItemDto{}, false
}

func (s *Server) searchChannels(ctx context.Context, p *principal, term string) []dto.BaseItemDto {
	term = strings.ToLower(term)
	var out []dto.BaseItemDto
	for i, ch := range s.liveChannels(ctx, p) {
		if strings.Contains(strings.ToLower(ch.Name), term) {
			out = append(out, s.channelItem(ch, i+1, nil))
		}
	}
	return out
}

// --- endpoints -------------------------------------------------------------

func (s *Server) handleLiveTvInfo(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	enabled := s.deps.Handlers.LiveChannels != nil && !p.Profile.IsKidsProfile
	users := []string{}
	if enabled {
		users = append(users, s.userID(p.Profile))
	}
	writeJSON(w, http.StatusOK, dto.LiveTvInfo{
		Services: []any{map[string]any{
			"Name": "mediastorm", "HomePageUrl": "", "Status": "Ok", "StatusMessage": "",
			"Version": ServerVersion, "HasUpdateAvailable": false, "IsVisible": true, "Tuners": []string{},
		}},
		IsEnabled:    enabled,
		EnabledUsers: users,
	})
}

func (s *Server) handleGuideInfo(w http.ResponseWriter, _ *http.Request) {
	now := time.Now().UTC()
	writeJSON(w, http.StatusOK, dto.GuideInfo{StartDate: now.Add(-time.Hour), EndDate: now.Add(7 * 24 * time.Hour)})
}

func (s *Server) handleChannels(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	// Jellyfin adds the current programme unless asked not to (jellyfin-web's
	// channel cards rely on it; its guide turns it off).
	withCurrent, set := queryBool(r, "AddCurrentProgram")
	if !set {
		withCurrent = true
	}
	list := numberedChannels(s.liveChannels(r.Context(), p))
	list = s.channelsShowing(p, list, programParams(r))
	list = s.channelOrder(r, p, list)
	start := max(parseIntDefault(queryValue(r, "StartIndex"), 0), 0)
	total := len(list)
	list = list[min(start, total):]
	if limit := parseIntDefault(queryValue(r, "Limit"), 0); limit > 0 && limit < len(list) {
		list = list[:limit]
	}
	// Only the page is rendered: a lineup can have thousands of channels.
	writeJSON(w, http.StatusOK, dto.NewQueryResult(s.renderChannels(p, list, withCurrent), total, min(start, total)))
}

// channelKindWindow is how far ahead a channel's programmes count for the
// guide's category filter.
const channelKindWindow = 2 * time.Hour

// channelsShowing applies the guide's category filter (IsMovie, IsSeries,
// IsSports, IsNews, IsKids) to channels: it keeps the channels airing a
// programme of any requested category now or in the next two hours. M3U
// channels carry no categories of their own, so their programmes decide
// (Jellyfin would match channel flags, which such sources leave empty).
func (s *Server) channelsShowing(p *principal, list []numberedChannel, params programQueryParams) []numberedChannel {
	var wanted []func(programKind) bool
	for _, f := range []struct {
		want *bool
		is   func(programKind) bool
	}{
		{params.IsMovie, func(k programKind) bool { return k.movie }},
		{params.IsSeries, func(k programKind) bool { return k.series }},
		{params.IsSports, func(k programKind) bool { return k.sports }},
		{params.IsNews, func(k programKind) bool { return k.news }},
		{params.IsKids, func(k programKind) bool { return k.kids }},
	} {
		if f.want != nil && *f.want {
			wanted = append(wanted, f.is)
		}
	}
	if len(wanted) == 0 {
		return list
	}
	channels := make([]liveChannel, len(list))
	for i, nc := range list {
		channels[i] = nc.ch
	}
	now := time.Now()
	sched := s.schedule(p, tvgIDs(channels), now, now.Add(channelKindWindow))
	out := make([]numberedChannel, 0, len(list))
	for _, nc := range list {
		if nc.ch.TvgID != "" && airsKind(sched[nc.ch.TvgID], wanted) {
			out = append(out, nc)
		}
	}
	return out
}

func airsKind(progs []models.EPGProgram, wanted []func(programKind) bool) bool {
	for _, prog := range progs {
		kind := classifyProgram(prog)
		for _, is := range wanted {
			if is(kind) {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleChannel(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	ref, ok := s.ids.get(pathVar(r, "id"))
	if !ok || ref.Kind != refChannel {
		writeError(w, http.StatusNotFound, "Channel not found")
		return
	}
	item, ok := s.channelByRef(r.Context(), p, ref)
	if !ok {
		writeError(w, http.StatusNotFound, "Channel not found")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// numberedChannel pairs a channel with its 1-based guide number.
type numberedChannel struct {
	ch     liveChannel
	number int
}

// channelsByTvg groups guide channels by tvg-id; HD/SD/backup variants of
// one channel commonly share a tvg-id and all need the same guide rows.
func (s *Server) channelsByTvg(channels []liveChannel, wanted map[string]bool) map[string][]numberedChannel {
	byTvg := map[string][]numberedChannel{}
	for i, ch := range channels {
		if ch.TvgID == "" || (len(wanted) > 0 && !wanted[s.channelGUID(ch)]) {
			continue
		}
		byTvg[ch.TvgID] = append(byTvg[ch.TvgID], numberedChannel{ch: ch, number: i + 1})
	}
	return byTvg
}

// handlePrograms serves GET and POST /LiveTv/Programs (POST carries the same
// fields as a JSON body).
func (s *Server) handlePrograms(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	page := s.queryPrograms(r.Context(), p, programParams(r))
	s.withTimers(r.Context(), p, page.Items)
	writeJSON(w, http.StatusOK, page)
}

// programQueryAhead is how far ahead a programme query without an end reads
// (as /LiveTv/Programs always did); an explicit end reads further.
const programQueryAhead = 24 * time.Hour

// programGuideHistory is how far back the guide keeps programmes (mediastorm
// keeps a week): a query for what has aired reads back that far.
const programGuideHistory = 7 * 24 * time.Hour

// programRow is a programme on one of the channels that air it. It points
// into the schedule read: a large guide is filtered and sorted without
// copying programmes.
type programRow struct {
	prog  *models.EPGProgram
	nc    *numberedChannel
	start time.Time // display time
	name  string    // sort name, for name order
}

// queryPrograms answers a programme query like Jellyfin: its date bounds,
// airing state, categories, genres and series timer filter the guide, the
// page is sorted (start date unless SortBy says otherwise), and only the
// page is rendered.
func (s *Server) queryPrograms(ctx context.Context, p *principal, params programQueryParams) dto.QueryResult[dto.BaseItemDto] {
	wanted := map[string]bool{}
	for _, id := range params.ChannelIDs {
		wanted[normalizeID(id)] = true
	}
	byTvg := s.channelsByTvg(s.liveChannels(ctx, p), wanted)
	var rule *models.RecordingRule
	if params.SeriesTimerID != "" {
		found, ok := s.ruleByCompactID(ctx, p, params.SeriesTimerID)
		if !ok {
			// Like Jellyfin: nothing rather than every programme.
			return dto.NewQueryResult[dto.BaseItemDto](nil, 0, 0)
		}
		rule = &found
	}
	genres := s.wantedGenres(params)
	kinds := params.filtersKinds()
	now := time.Now()
	start, end := params.window(now)
	offset := s.epgOffset(p)
	var rows []programRow
	if len(byTvg) > 0 && end.After(start) {
		ids := make([]string, 0, len(byTvg))
		for tvg := range byTvg {
			ids = append(ids, tvg)
		}
		for tvg, progs := range s.schedule(p, ids, start, end) {
			channels := byTvg[tvg]
			for i := range progs {
				prog := &progs[i]
				shownStart := prog.Start.Add(offset)
				if !params.matchesTimes(shownStart, prog.Stop.Add(offset), now) || !hasGenre(prog.Categories, genres) ||
					(kinds && !classifyProgram(*prog).matches(params)) {
					continue
				}
				for j := range channels {
					if rule != nil && !ruleCovers(rule, prog.Title, channels[j].ch) {
						continue
					}
					rows = append(rows, programRow{prog: prog, nc: &channels[j], start: shownStart})
				}
			}
		}
	}
	sortProgramRows(rows, params.SortBy, params.SortOrder)
	total := len(rows)
	first := min(max(params.StartIndex, 0), total)
	rows = rows[first:]
	if params.Limit > 0 && params.Limit < len(rows) {
		rows = rows[:params.Limit]
	}
	items := make([]dto.BaseItemDto, 0, len(rows))
	for _, row := range rows {
		items = append(items, s.programItem(row.nc.ch, row.nc.number, *row.prog, offset))
	}
	return dto.NewQueryResult(items, total, first)
}

// filtersKinds reports whether the query asks for programme kinds (only
// then is every programme classified).
func (q programQueryParams) filtersKinds() bool {
	return q.IsMovie != nil || q.IsSeries != nil || q.IsSports != nil || q.IsNews != nil || q.IsKids != nil
}

// window is the span of the guide a query reads: from its earliest start or
// end bound to its latest one. Without a lower bound it starts an hour ago,
// or as far back as the guide keeps for a query about the past (what has
// aired, or what started or ended before then); without an upper bound it
// ends a day ahead, or now for what has aired.
func (q programQueryParams) window(now time.Time) (time.Time, time.Time) {
	start, end := now.Add(-time.Hour), now.Add(programQueryAhead)
	aired := q.HasAired != nil && *q.HasAired
	if aired || (q.MaxStartDate != nil && q.MaxStartDate.Before(start)) || (q.MaxEndDate != nil && q.MaxEndDate.Before(now)) {
		start = now.Add(-programGuideHistory)
	}
	if q.MinStartDate != nil || q.MinEndDate != nil {
		start = time.Time{}
		for _, t := range []*time.Time{q.MinStartDate, q.MinEndDate} {
			if t != nil && t.After(start) {
				start = *t
			}
		}
	}
	if aired {
		end = now
	}
	if q.MaxStartDate != nil || q.MaxEndDate != nil {
		end = time.Time{}
		if q.MaxStartDate != nil {
			end = q.MaxStartDate.Add(time.Second) // a programme starting right then counts
		}
		if q.MaxEndDate != nil && (end.IsZero() || q.MaxEndDate.Before(end)) {
			end = *q.MaxEndDate
		}
	}
	return start, end
}

// matchesTimes applies the date bounds and the airing state to a programme
// (display times).
func (q programQueryParams) matchesTimes(start, stop, now time.Time) bool {
	switch {
	case q.MinStartDate != nil && start.Before(*q.MinStartDate),
		q.MaxStartDate != nil && start.After(*q.MaxStartDate),
		q.MinEndDate != nil && stop.Before(*q.MinEndDate),
		q.MaxEndDate != nil && stop.After(*q.MaxEndDate),
		q.IsAiring != nil && *q.IsAiring != (start.Before(now) && stop.After(now)),
		q.HasAired != nil && *q.HasAired != stop.Before(now):
		return false
	}
	return true
}

// wantedGenres is the lowercased genre names a query asks for: Genres by
// name, GenreIds by the genre items the bridge handed out.
func (s *Server) wantedGenres(q programQueryParams) map[string]bool {
	out := map[string]bool{}
	for _, name := range q.Genres {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			out[name] = true
		}
	}
	for _, id := range q.GenreIDs {
		if ref, ok := s.ids.get(id); ok && ref.Kind == refGenre {
			out[strings.TrimPrefix(ref.Source, "genre:")] = true
		} else {
			out["\x00"+id] = true // an unknown genre matches nothing
		}
	}
	return out
}

func hasGenre(categories []string, genres map[string]bool) bool {
	if len(genres) == 0 {
		return true
	}
	for _, c := range categories {
		if genres[strings.ToLower(strings.TrimSpace(c))] {
			return true
		}
	}
	return false
}

// ruleCovers reports whether a recording rule (series timer) covers an
// airing of a title on a channel, whatever its "new airings only" setting.
func ruleCovers(rule *models.RecordingRule, title string, ch liveChannel) bool {
	covering := *rule
	covering.Enabled, covering.NewOnly = true, false
	return ruleMatches(covering, title, ch)
}

// sortProgramRows orders programmes by the first SortBy key (StartDate,
// Name/SortName, Random; StartDate otherwise), then by start and channel.
func sortProgramRows(rows []programRow, sortBy, sortOrder []string) {
	key := "startdate"
	if len(sortBy) > 0 {
		key = strings.ToLower(sortBy[0])
	}
	if key == "random" {
		rand.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
		return
	}
	byName := key == "name" || key == "sortname"
	if byName {
		for i := range rows {
			rows[i].name = sortName(rows[i].prog.Title)
		}
	}
	desc := len(sortOrder) > 0 && strings.EqualFold(sortOrder[0], "Descending")
	sort.Slice(rows, func(i, j int) bool {
		a, b := &rows[i], &rows[j]
		if desc {
			a, b = b, a
		}
		if byName && a.name != b.name {
			return a.name < b.name
		}
		if !a.start.Equal(b.start) {
			return a.start.Before(b.start)
		}
		return a.nc.number < b.nc.number
	})
}

// handleRecommendedPrograms serves /LiveTv/Programs/Recommended. As in
// Jellyfin, only IsAiring=true asks for what is on now (Android TV's "On
// now"); anything else is a programme query (its "Coming up" sends
// IsAiring=false and HasAired=false).
func (s *Server) handleRecommendedPrograms(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	params := programParams(r)
	if params.IsAiring == nil || !*params.IsAiring {
		page := s.queryPrograms(r.Context(), p, params)
		s.withTimers(r.Context(), p, page.Items)
		writeJSON(w, http.StatusOK, page)
		return
	}
	byTvg := s.channelsByTvg(s.liveChannels(r.Context(), p), nil)
	now := time.Now()
	offset := s.epgOffset(p)
	type numbered struct {
		number   int
		favorite bool
		item     dto.BaseItemDto
	}
	favorites := s.favoriteChannels(p)
	var rows []numbered
	ids := make([]string, 0, len(byTvg))
	for tvg := range byTvg {
		ids = append(ids, tvg)
	}
	for tvg, progs := range s.schedule(p, ids, now.Add(-time.Minute), now.Add(time.Minute)) {
		if len(progs) == 0 || !classifyProgram(progs[0]).matches(params) {
			continue
		}
		for _, nc := range byTvg[tvg] {
			rows = append(rows, numbered{nc.number, favorites[nc.ch.ID], s.programItem(nc.ch, nc.number, progs[0], offset)})
		}
	}
	// Favourite channels first, as Jellyfin's recommendation score has them.
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].favorite != rows[j].favorite {
			return rows[i].favorite
		}
		return rows[i].number < rows[j].number
	})
	items := make([]dto.BaseItemDto, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.item)
	}
	page := s.page(items, itemQuery{Limit: params.Limit})
	s.withTimers(r.Context(), p, page.Items)
	writeJSON(w, http.StatusOK, page)
}

type programQueryParams struct {
	ChannelIDs   []string
	MinStartDate *time.Time
	MaxStartDate *time.Time
	MinEndDate   *time.Time
	MaxEndDate   *time.Time
	IsAiring     *bool
	HasAired     *bool
	// Programme kinds (the Live TV page's rows); nil = any.
	IsMovie, IsSeries, IsSports, IsNews, IsKids *bool
	// Genres are names, GenreIDs genre item IDs; SeriesTimerID keeps the
	// airings a series timer covers.
	Genres, GenreIDs  []string
	SeriesTimerID     string
	SortBy, SortOrder []string
	StartIndex        int
	Limit             int
}

func programParams(r *http.Request) programQueryParams {
	var body struct {
		ChannelIDs    []string   `json:"ChannelIds"`
		MinStartDate  *time.Time `json:"MinStartDate"`
		MaxStartDate  *time.Time `json:"MaxStartDate"`
		MinEndDate    *time.Time `json:"MinEndDate"`
		MaxEndDate    *time.Time `json:"MaxEndDate"`
		IsAiring      *bool      `json:"IsAiring"`
		HasAired      *bool      `json:"HasAired"`
		IsMovie       *bool      `json:"IsMovie"`
		IsSeries      *bool      `json:"IsSeries"`
		IsSports      *bool      `json:"IsSports"`
		IsNews        *bool      `json:"IsNews"`
		IsKids        *bool      `json:"IsKids"`
		Genres        []string   `json:"Genres"`
		GenreIDs      []string   `json:"GenreIds"`
		SeriesTimerID string     `json:"SeriesTimerId"`
		SortBy        []string   `json:"SortBy"`
		SortOrder     []string   `json:"SortOrder"`
		StartIndex    int        `json:"StartIndex"`
		Limit         int        `json:"Limit"`
	}
	if r.Method == http.MethodPost {
		_ = jsonDecode(r, &body)
	}
	out := programQueryParams{
		ChannelIDs: body.ChannelIDs, MinStartDate: body.MinStartDate, MaxStartDate: body.MaxStartDate,
		MinEndDate: body.MinEndDate, MaxEndDate: body.MaxEndDate,
		IsAiring: body.IsAiring, HasAired: body.HasAired, StartIndex: body.StartIndex, Limit: body.Limit,
		IsMovie: body.IsMovie, IsSeries: body.IsSeries, IsSports: body.IsSports, IsNews: body.IsNews, IsKids: body.IsKids,
		Genres: body.Genres, GenreIDs: body.GenreIDs, SeriesTimerID: body.SeriesTimerID, SortBy: body.SortBy, SortOrder: body.SortOrder,
	}
	for key, dst := range map[string]**bool{"IsMovie": &out.IsMovie, "IsSeries": &out.IsSeries, "IsSports": &out.IsSports, "IsNews": &out.IsNews, "IsKids": &out.IsKids} {
		if v, ok := queryBool(r, key); ok {
			*dst = &v
		}
	}
	if ids := queryList(r, "ChannelIds"); len(ids) > 0 {
		out.ChannelIDs = ids
	}
	for key, dst := range map[string]**time.Time{"MinStartDate": &out.MinStartDate, "MaxStartDate": &out.MaxStartDate, "MinEndDate": &out.MinEndDate, "MaxEndDate": &out.MaxEndDate} {
		if t := parseDate(queryValue(r, key)); t != nil {
			*dst = t
		}
	}
	if v, ok := queryBool(r, "IsAiring"); ok {
		out.IsAiring = &v
	}
	if v, ok := queryBool(r, "HasAired"); ok {
		out.HasAired = &v
	}
	// Genres are pipe-separated (names may contain commas), GenreIds commas.
	if v := queryValue(r, "Genres"); v != "" {
		out.Genres = strings.Split(v, "|")
	}
	if ids := queryList(r, "GenreIds"); len(ids) > 0 {
		out.GenreIDs = ids
	}
	if v := queryValue(r, "SeriesTimerId"); v != "" {
		out.SeriesTimerID = v
	}
	if v := queryList(r, "SortBy"); len(v) > 0 {
		out.SortBy = v
	}
	if v := queryList(r, "SortOrder"); len(v) > 0 {
		out.SortOrder = v
	}
	if v := queryValue(r, "StartIndex"); v != "" {
		out.StartIndex = parseIntDefault(v, 0)
	}
	if v := queryValue(r, "Limit"); v != "" {
		out.Limit = parseIntDefault(v, 0)
	}
	return out
}

// --- live playback ----------------------------------------------------------

// livePlaybackInfo returns an HLS source for a channel (or the channel behind
// a currently airing programme). RequiresOpening=false avoids the
// /LiveStreams/Open round trip.
func (s *Server) livePlaybackInfo(w http.ResponseWriter, r *http.Request, p *principal, itemID string, ref itemRef) {
	channelSourceID := ref.Source
	if ref.Kind == refProgram {
		channelSourceID, _, _ = strings.Cut(ref.Source, "@")
	}
	ch, _, ok := s.findChannel(r.Context(), p, channelSourceID)
	if !ok {
		writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{}, ErrorCode: "NoCompatibleStream"})
		return
	}
	s.noteChannelPlayed(p, ch.ID) // the guide's "recently played" order
	channelRef, _ := s.ids.get(s.channelGUID(ch))
	// A programme that has ended plays from the provider's archive, when it
	// keeps one; anything else tunes the channel.
	archive, archived := s.catchupChannel(r.Context(), p, ch, ref)
	if archived {
		ch = archive
	}
	sess := &playSession{
		ID:            randomHex(16),
		MediaSourceID: randomHex(16),
		ItemID:        itemID,
		ProfileID:     p.Profile.ID,
		DeviceID:      p.Client.DeviceID,
		Ref:           channelRef,
		Live:          true,
		liveURL:       ch.URL,
		live:          &ch,
		owner:         p,
		hls:           map[string]string{},
		hlsFiles:      map[string]string{},
		hlsOwners:     map[string]bool{},
	}
	s.plays.add(sess)

	q := url.Values{"PlaySessionId": {sess.ID}, "MediaSourceId": {sess.MediaSourceID}, "ApiKey": {p.Session.Token}}
	source := dto.MediaSourceInfo{
		Protocol:                "File",
		ID:                      sess.MediaSourceID,
		Type:                    "Default",
		Container:               "ts",
		Name:                    ch.Name,
		IsRemote:                false,
		IsInfiniteStream:        true,
		SupportsTranscoding:     true,
		SupportsDirectStream:    false,
		SupportsDirectPlay:      false,
		MediaStreams:            []dto.MediaStream{{Type: "Video", Index: 0, Codec: "h264", IsDefault: true}, {Type: "Audio", Index: 1, Codec: "aac", IsDefault: true}},
		MediaAttachments:        []any{},
		Formats:                 []string{},
		RequiredHTTPHeaders:     map[string]string{},
		TranscodingURL:          fmt.Sprintf("/videos/%s/master.m3u8?%s", itemID, q.Encode()),
		TranscodingSubProtocol:  "hls",
		TranscodingContainer:    "ts",
		DefaultAudioStreamIndex: intPtr(1),
	}
	// Live channels are never offered for direct play: only native clients
	// could use the raw MPEG-TS, and they also play the HLS URL.
	writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{source}, PlaySessionID: sess.ID})
}

func (s *Server) ensureLiveHLS(ctx context.Context, p *principal, sess *playSession) (string, string, error) {
	sess.createMu.Lock()
	defer sess.createMu.Unlock()
	if id, file, ok := s.liveHLSSession(ctx, p, sess, "live"); ok {
		return id, file, nil
	}
	sess.mu.Lock()
	ch := sess.live
	sess.mu.Unlock()
	if ch == nil {
		return "", "", fmt.Errorf("unknown channel")
	}
	q := url.Values{
		"url":         {ch.URL},
		"profileId":   {p.Profile.ID},
		"profileName": {p.Profile.Name},
		"target":      {s.liveTarget()},
		"title":       {ch.Name},
		"mediaType":   {"live"},
	}
	if ch.SourceID != "" {
		q.Set("sourceId", ch.SourceID)
	}
	if ch.PlaybackID != "" {
		q.Set("channelId", ch.PlaybackID)
	}
	if s.liveTimeshift() && !ch.archive { // an archive plays from the programme's start
		q.Set("timeshift", "1")
		// Without the backlog of the source's own DVR window: jellyfin-web places its live seek
		// bar by wall-clock time, counting media time from the moment playback started, so a
		// playlist reaching back before the tune-in would put every position off by its length
		// and make the time before the tune-in unreachable.
		q.Set("timeshiftBacklog", "0")
	}
	var resp hlsStartResponse
	if code, err := callJSON(s.deps.Handlers.LiveHLSStart, internalRequest(s.transcodeAllow(ctx), p, http.MethodGet, "/api/live/hls/start?"+q.Encode(), nil, nil), &resp); err != nil {
		return "", "", classifyStartError(code, err)
	}
	if resp.SessionID == "" {
		return "", "", fmt.Errorf("no live HLS session returned")
	}
	sess.mu.Lock()
	sess.hls["live"] = resp.SessionID
	sess.hlsFiles[resp.SessionID] = playlistFile(resp.PlaylistURL)
	sess.hlsOwners[resp.SessionID] = true
	sess.mu.Unlock()
	return resp.SessionID, resp.PlaylistURL, nil
}

// forwardLiveStream serves a channel as a continuous MPEG-TS for direct play.
func (s *Server) forwardLiveStream(w http.ResponseWriter, r *http.Request, p *principal, sess *playSession) {
	sess.mu.Lock()
	ch := sess.live
	sess.mu.Unlock()
	if ch == nil || s.deps.Handlers.LiveStream == nil {
		writeError(w, http.StatusNotFound, "Channel not available")
		return
	}
	q := url.Values{"url": {ch.URL}, "profileId": {p.Profile.ID}}
	if ch.SourceID != "" {
		q.Set("liveSourceId", ch.SourceID)
	}
	// The bridge's own switches may allow an audio encode the server-wide setting refuses.
	forward(w, r.WithContext(s.transcodeAllow(r.Context())), p, s.deps.Handlers.LiveStream, "/api/live/stream?"+q.Encode(), nil)
}
