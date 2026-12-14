package jellyfinbridge

import (
	"context"
	"math/rand"
	"net/http"
	"sort"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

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
