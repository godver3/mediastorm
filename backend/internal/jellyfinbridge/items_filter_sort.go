package jellyfinbridge

import (
	"cmp"
	"context"
	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/internal/mediaidentity"
	"novastream/models"
)

// maxSeasonTallies bounds the season counts kept; they start over beyond it.
const maxSeasonTallies = 50_000

// noteSeasons keeps how many seasons a series has, so that lists can tell
// without asking the metadata services for every series.
func (s *Server) noteSeasons(series seriesRef, details *models.SeriesDetails) {
	if series.Ordering != "" || series.GUID == "" {
		return // other orderings number other seasons
	}
	var seasons seasonTally
	for _, season := range details.Seasons {
		if len(airedEpisodes(season.Episodes)) == 0 {
			continue
		}
		seasons.all++
		if season.Number > 0 {
			seasons.numbered++
		}
	}
	if seasons.all == 0 {
		s.seasons.Delete(series.GUID)
		return
	}
	if _, known := s.seasons.Swap(series.GUID, seasons); !known && s.seasonCount.Add(1) > maxSeasonTallies {
		s.seasons.Clear()
		s.seasonCount.Store(0)
	}
}

// seasonTally counts a series' seasons with aired episodes, and those of
// them that are not specials (which Plex counts apart).
type seasonTally struct{ all, numbered int }

// refreshSeries fills in artwork/name from fetched series details.
func (s *Server) refreshSeries(series seriesRef, title models.Title) seriesRef {
	rich := titleFromMetadata(title)
	info := series.Info
	info.Name = firstNonEmpty(rich.Name, info.Name)
	info.Poster = firstNonEmpty(rich.Poster, info.Poster)
	info.Backdrop = firstNonEmpty(rich.Backdrop, info.Backdrop)
	info.Logo = firstNonEmpty(rich.Logo, info.Logo)
	if rich.Year != 0 {
		info.Year = rich.Year
	}
	info.ExternalIDs = mediaidentity.MergeExternalIDs(rich.ExternalIDs, info.ExternalIDs)
	series.Info = info
	s.ids.putTrusted(refSeries, series.Src, info.context())
	return series
}

// airedEpisodes drops episodes that have not aired yet; they cannot be
// resolved to a stream, and Jellyfin hides missing episodes by default.
func airedEpisodes(eps []models.SeriesEpisode) []models.SeriesEpisode {
	now := time.Now()
	var out []models.SeriesEpisode
	for _, ep := range eps {
		if d := parseDate(firstNonEmpty(ep.AiredDateTimeUTC, ep.AiredDate)); d != nil && d.After(now) {
			continue
		}
		out = append(out, ep)
	}
	return out
}

// seriesEpisodes lists aired episodes of one season, or all regular seasons
// (season < 0), in airing order.
func (s *Server) seriesEpisodes(ctx context.Context, u *userState, series seriesRef, season int) []dto.BaseItemDto {
	details, err := s.seriesDetails(ctx, series.Info, series.Ordering)
	if err != nil || details == nil {
		return nil
	}
	series = s.refreshSeries(series, details.Title)
	var out []dto.BaseItemDto
	for _, sn := range details.Seasons {
		if season >= 0 && sn.Number != season {
			continue
		}
		if season < 0 && sn.Number == 0 {
			continue
		}
		// Register the actual season cover even when episodes are requested
		// first (continue watching, recursive browsing, or a direct link).
		s.seasonItem(nil, series, sn)
		for _, ep := range airedEpisodes(sn.Episodes) {
			out = append(out, s.episodeItem(u, series, episodeFromMetadata(ep)))
		}
	}
	return out
}

// seriesEpisodesWithSpecials lists every aired episode of a series, specials
// included, as Jellyfin's /Shows/{id}/Episodes does without a season: a
// special started with queueing (StartItemId) or asked for its neighbours
// (AdjacentTo) must be in the list. Specials follow the regular seasons, so
// playing the series from the top still starts with its first episode.
func (s *Server) seriesEpisodesWithSpecials(ctx context.Context, u *userState, series seriesRef) []dto.BaseItemDto {
	details, err := s.seriesDetails(ctx, series.Info, series.Ordering)
	if err != nil || details == nil {
		return nil
	}
	series = s.refreshSeries(series, details.Title)
	var regular, specials []dto.BaseItemDto
	for _, sn := range details.Seasons {
		s.seasonItem(nil, series, sn)
		for _, ep := range airedEpisodes(sn.Episodes) {
			item := s.episodeItem(u, series, episodeFromMetadata(ep))
			if sn.Number == 0 {
				specials = append(specials, item)
			} else {
				regular = append(regular, item)
			}
		}
	}
	return append(regular, specials...)
}

// filterItems applies type, favorite, played, genre and name filters.
func (s *Server) filterItems(u *userState, q itemQuery, items []dto.BaseItemDto) []dto.BaseItemDto {
	out := items[:0:0]
	for _, item := range items {
		if (len(q.IncludeTypes) > 0 || len(q.ExcludeTypes) > 0) && !q.wants(item.Type) {
			continue
		}
		if q.IsFavorite != nil && (item.UserData == nil || item.UserData.IsFavorite != *q.IsFavorite) {
			continue
		}
		if q.IsPlayed != nil && (item.UserData == nil || item.UserData.Played != *q.IsPlayed) {
			continue
		}
		if containsFold(q.Filters, "IsResumable") && (item.UserData == nil || item.UserData.PlaybackPositionTicks <= 0) {
			continue
		}
		if len(q.Studios) > 0 && !anyFold(studioNames(item.Studios), q.Studios) {
			continue
		}
		if len(q.Genres) > 0 && !anyFold(item.Genres, q.Genres) {
			continue
		}
		if q.NameStarts != "" && !strings.HasPrefix(strings.ToLower(item.SortName), strings.ToLower(q.NameStarts)) {
			continue
		}
		if q.NameLessThan != "" && strings.ToLower(item.SortName) >= strings.ToLower(q.NameLessThan) {
			continue
		}
		if len(q.Years) > 0 && (item.ProductionYear == nil || !containsFold(q.Years, strconv.Itoa(*item.ProductionYear))) {
			continue
		}
		if len(q.SeriesStatus) > 0 && item.Type == dto.KindSeries && !containsFold(q.SeriesStatus, item.Status) {
			continue
		}
		if !q.itemFilters.match(item) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func studioNames(pairs []dto.NameGuidPair) []string {
	names := make([]string, len(pairs))
	for i, p := range pairs {
		names[i] = p.Name
	}
	return names
}

func anyFold(have, want []string) bool {
	for _, w := range want {
		if containsFold(have, w) {
			return true
		}
	}
	return false
}

// page sorts and slices items into a QueryResult.
func (s *Server) page(items []dto.BaseItemDto, q itemQuery) dto.QueryResult[dto.BaseItemDto] {
	sortItems(items, q.SortBy, q.SortOrder)
	total := len(items)
	start := q.StartIndex
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	end := total
	if q.Limit > 0 && q.Limit < total-start {
		end = start + q.Limit
	}
	return dto.NewQueryResult(items[start:end], total, start)
}

// sortItems sorts by every SortBy key in turn, as Jellyfin does. order is a
// comma-separated SortOrder list matched to the keys by position; keys past
// its end take its first entry (Ascending when empty).
func sortItems(items []dto.BaseItemDto, sortBy []string, order string) {
	if len(sortBy) == 0 {
		return
	}
	var orders []string
	for _, o := range strings.Split(order, ",") {
		if o = strings.TrimSpace(o); o != "" {
			orders = append(orders, o)
		}
	}
	type sortKey struct {
		by   string
		desc bool
	}
	keys := make([]sortKey, 0, len(sortBy))
	for i, by := range sortBy {
		by = strings.ToLower(strings.TrimSpace(by))
		// Random orders what the keys before it leave equal (jellyfin-web's
		// backdrops: IsFavoriteOrLiked,Random); keys after it never matter.
		if by == "random" {
			rand.Shuffle(len(items), func(i, j int) { items[i], items[j] = items[j], items[i] })
			break
		}
		o := ""
		if i < len(orders) {
			o = orders[i]
		} else if len(orders) > 0 {
			o = orders[0]
		}
		keys = append(keys, sortKey{by: by, desc: strings.EqualFold(o, "Descending")})
	}
	sort.SliceStable(items, func(i, j int) bool {
		for _, k := range keys {
			if c := compareItems(k.by, items[i], items[j]); c != 0 {
				return (c < 0) != k.desc
			}
		}
		return false
	})
}

// compareItems orders two items by one Jellyfin sort key (ItemSortBy);
// missing values sort first.
func compareItems(by string, a, b dto.BaseItemDto) int {
	switch by {
	case "datecreated", "datelastcontentadded":
		return timeOf(a.DateCreated).Compare(timeOf(b.DateCreated))
	case "premieredate":
		return timeOf(a.PremiereDate).Compare(timeOf(b.PremiereDate))
	case "productionyear":
		if c := cmpInt(a.ProductionYear, b.ProductionYear); c != 0 {
			return c
		}
		return timeOf(a.PremiereDate).Compare(timeOf(b.PremiereDate))
	case "startdate", "airtime":
		return timeOf(firstTime(a.StartDate, a.PremiereDate)).Compare(timeOf(firstTime(b.StartDate, b.PremiereDate)))
	case "communityrating":
		return cmpFloat(floatOf(a.CommunityRating), floatOf(b.CommunityRating))
	case "criticrating":
		return cmpFloat(floatOf(a.CriticRating), floatOf(b.CriticRating))
	case "dateplayed", "seriesdateplayed":
		return timeOf(userDataPlayed(a)).Compare(timeOf(userDataPlayed(b)))
	case "playcount":
		return cmpInt(intPtr(userDataInt(a, func(d *dto.UserItemData) int { return d.PlayCount })), intPtr(userDataInt(b, func(d *dto.UserItemData) int { return d.PlayCount })))
	case "isplayed", "isunplayed":
		played := func(item dto.BaseItemDto) int {
			return userDataInt(item, func(d *dto.UserItemData) int { return boolInt(d.Played) })
		}
		c := played(a) - played(b)
		if by == "isunplayed" {
			c = -c
		}
		return c
	case "isfavoriteorliked":
		return userDataInt(a, func(d *dto.UserItemData) int { return boolInt(d.IsFavorite) }) - userDataInt(b, func(d *dto.UserItemData) int { return boolInt(d.IsFavorite) })
	case "isfolder":
		return boolInt(a.IsFolder != nil && *a.IsFolder) - boolInt(b.IsFolder != nil && *b.IsFolder)
	case "runtime":
		return cmp.Compare(int64Of(a.RunTimeTicks), int64Of(b.RunTimeTicks))
	case "indexnumber":
		return cmpInt(a.IndexNumber, b.IndexNumber)
	case "parentindexnumber":
		return cmpInt(a.ParentIndexNumber, b.ParentIndexNumber)
	case "airedepisodeorder":
		if c := cmpInt(a.ParentIndexNumber, b.ParentIndexNumber); c != 0 {
			return c
		}
		return cmpInt(a.IndexNumber, b.IndexNumber)
	case "officialrating":
		return strings.Compare(a.OfficialRating, b.OfficialRating)
	case "studio":
		return strings.Compare(strings.ToLower(firstStudio(a)), strings.ToLower(firstStudio(b)))
	case "name":
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	case "seriessortname":
		return strings.Compare(seriesSortName(a), seriesSortName(b))
	default: // SortName, Default and keys without data (SearchScore, ...)
		return strings.Compare(a.SortName, b.SortName)
	}
}

func seriesSortName(item dto.BaseItemDto) string {
	if item.SeriesName != "" {
		return sortName(item.SeriesName)
	}
	return item.SortName
}

func firstStudio(item dto.BaseItemDto) string {
	if len(item.Studios) == 0 {
		return ""
	}
	return item.Studios[0].Name
}

func firstTime(values ...*time.Time) *time.Time {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func userDataInt(item dto.BaseItemDto, get func(*dto.UserItemData) int) int {
	if item.UserData == nil {
		return 0
	}
	return get(item.UserData)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func cmpInt(a, b *int) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return *a - *b
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func timeOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func floatOf(f *float64) float64 {
	if f == nil {
		return 0
	}
	return *f
}

func int64Of(n *int64) int64 {
	if n == nil {
		return 0
	}
	return *n
}

func userDataPlayed(item dto.BaseItemDto) *time.Time {
	if item.UserData == nil {
		return nil
	}
	return item.UserData.LastPlayedDate
}

// --- single item ---------------------------------------------------------

func (s *Server) handleItem(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	u := s.newUserState(p.Profile.ID)
	id := pathVar(r, "id")
	item, ok := s.itemByID(r.Context(), p, u, id, true)
	if !ok {
		writeError(w, http.StatusNotFound, "Item not found")
		return
	}
	// No search or prequeue starts here: some clients fetch every item of a
	// library this way, which would hit the indexers once per title. Versions
	// list releases already found; playback starts the search.
	if ref, ok := s.ids.get(item.ID); ok {
		// Picking "Find releases…" loads it as an item (Android TV does on
		// selection, jellyfin-web before playing it): that asks for the
		// releases, so start the search. They are listed when the item is
		// opened again.
		if v := requestedVersion(r); v != "" && v == s.findReleasesID(p, item.ID) && s.releaseVersionCount() > 0 {
			s.releasesFor(p, item.ID, ref)
		}
		if ref.Kind == refLocal {
			s.localVersions(r.Context(), p, &item, ref)
		} else {
			s.itemVersions(p, &item, ref)
		}
	}
	items := []dto.BaseItemDto{item}
	s.withTimers(r.Context(), p, items)
	s.withTrickplay(p, items)
	s.withStreamDetails(p, items)
	withPlayableSources(items)
	if v := requestedVersion(r); v != "" {
		asVersion(&items[0], v)
	}
	writeJSON(w, http.StatusOK, items[0])
}
