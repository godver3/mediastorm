package jellyfinbridge

import (
	"context"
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
	return s.renderChannels(p, channelsNamed(numberedChannels(s.liveChannels(ctx, p)), term), false)
}

// channelsNamed keeps the channels whose name contains term.
func channelsNamed(list []numberedChannel, term string) []numberedChannel {
	term = strings.ToLower(term)
	kept := list[:0:0]
	for _, nc := range list {
		if strings.Contains(strings.ToLower(nc.ch.Name), term) {
			kept = append(kept, nc)
		}
	}
	return kept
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
	favoritesFirst, _ := queryBool(r, "EnableFavoriteSorting")
	list = s.channelOrder(r, p, list, favoritesFirst)
	start := max(parseIntDefault(queryValue(r, "StartIndex"), 0), 0)
	total := len(list)
	list = list[min(start, total):]
	if limit := parseIntDefault(queryValue(r, "Limit"), 0); limit > 0 && limit < len(list) {
		list = list[:limit]
	}
	// Only the page is rendered: a lineup can have thousands of channels.
	writeJSON(w, http.StatusOK, dto.NewQueryResult(s.renderChannels(p, list, withCurrent), total, min(start, total)))
}

// queryChannels answers an /Items query for channels alone (onlyChannels),
// which is how Jellyfin for Roku loads its guide, its favourite channels and
// a random channel: the channels of /LiveTv/Channels, in the same order.
// EnableFavoriteSorting is not a parameter of /Items; the Roku app always
// sends it and moves favourites up itself, if its user wants that.
func (s *Server) queryChannels(r *http.Request, p *principal, q itemQuery) dto.QueryResult[dto.BaseItemDto] {
	list := channelsNamed(numberedChannels(s.liveChannels(r.Context(), p)), q.SearchTerm)
	list = s.channelOrder(r, p, list, false)
	items := s.renderChannels(p, list, false)
	byID := make(map[string]numberedChannel, len(list))
	for i, item := range items {
		byID[item.ID] = list[i]
	}
	if !containsFold(q.SortBy, "Random") {
		q.SortBy = nil // in order already
	}
	page := s.page(s.filterItems(s.newUserState(p.Profile.ID), q, items), q)
	if withCurrent, set := queryBool(r, "AddCurrentProgram"); set && !withCurrent {
		return page
	}
	// The guide is only read for the page: a lineup can have thousands of
	// channels.
	shown := make([]numberedChannel, len(page.Items))
	for i, item := range page.Items {
		shown[i] = byID[item.ID]
	}
	page.Items = s.renderChannels(p, shown, true)
	return page
}

// channelKindWindow is how far ahead a channel's programmes count for the
// guide's category filter.
const channelKindWindow = 2 * time.Hour
