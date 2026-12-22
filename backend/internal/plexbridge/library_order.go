package plexbridge

import (
	"cmp"
	"math/rand/v2"
	"novastream/internal/jellyfinbridge/dto"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type ordering struct {
	key, title, dir string
	by              func(a, b dto.BaseItemDto) int
}

var article = regexp.MustCompile(`^(?i)(the|a|an) `)

// sortTitle is what a title is filed under: the core's name for that, and for
// episodes, which it only numbers, the show's.
func sortTitle(it dto.BaseItemDto) string {
	name := it.SortName
	if it.Type == dto.KindEpisode || it.Type == dto.KindSeason {
		name = it.SeriesName
	}
	if name == "" {
		name = it.Name
	}
	return strings.TrimSpace(article.ReplaceAllString(strings.ToLower(name), ""))
}

func number(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func when(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.Unix()
}

func played(it dto.BaseItemDto) (count int, at int64, offset int64) {
	if it.UserData == nil {
		return 0, 0, 0
	}
	count = it.UserData.PlayCount
	if it.UserData.Played {
		count = max(count, 1)
	}
	return count, when(it.UserData.LastPlayedDate), it.UserData.PlaybackPositionTicks
}

var orderings = []ordering{
	{"titleSort", "Title", "asc", func(a, b dto.BaseItemDto) int {
		return cmp.Or(cmp.Compare(sortTitle(a), sortTitle(b)), cmp.Compare(deref(a.ParentIndexNumber), deref(b.ParentIndexNumber)), cmp.Compare(deref(a.IndexNumber), deref(b.IndexNumber)))
	}},
	{"year", "Year", "desc", func(a, b dto.BaseItemDto) int {
		return cmp.Compare(deref(a.ProductionYear), deref(b.ProductionYear))
	}},
	{"originallyAvailableAt", "Release Date", "desc", func(a, b dto.BaseItemDto) int { // episodes without dates by number
		return cmp.Or(cmp.Compare(when(a.PremiereDate), when(b.PremiereDate)), cmp.Compare(deref(a.ProductionYear), deref(b.ProductionYear)),
			cmp.Compare(deref(a.ParentIndexNumber), deref(b.ParentIndexNumber)), cmp.Compare(deref(a.IndexNumber), deref(b.IndexNumber)))
	}},
	{"rating", "Critic Rating", "desc", func(a, b dto.BaseItemDto) int { return cmp.Compare(number(a.CriticRating), number(b.CriticRating)) }},
	{"audienceRating", "Audience Rating", "desc", func(a, b dto.BaseItemDto) int {
		return cmp.Compare(number(a.CommunityRating), number(b.CommunityRating))
	}},
	{"contentRating", "Content Rating", "desc", func(a, b dto.BaseItemDto) int { return cmp.Compare(a.OfficialRating, b.OfficialRating) }},
	{"duration", "Duration", "desc", func(a, b dto.BaseItemDto) int { return cmp.Compare(millis(a.RunTimeTicks), millis(b.RunTimeTicks)) }},
	{"viewOffset", "Progress", "desc", func(a, b dto.BaseItemDto) int {
		_, _, x := played(a)
		_, _, y := played(b)
		return cmp.Compare(x, y)
	}},
	{"viewCount", "Plays", "desc", func(a, b dto.BaseItemDto) int {
		x, _, _ := played(a)
		y, _, _ := played(b)
		return cmp.Compare(x, y)
	}},
	{"addedAt", "Date Added", "desc", func(a, b dto.BaseItemDto) int { return cmp.Compare(when(a.DateCreated), when(b.DateCreated)) }},
	{"lastViewedAt", "Date Viewed", "desc", func(a, b dto.BaseItemDto) int {
		_, x, _ := played(a)
		_, y, _ := played(b)
		return cmp.Compare(x, y)
	}},
	{"random", "Randomly", "desc", nil},
}

// arrange sorts by a Plex sort expression ("year:desc,titleSort"). "core"
// keeps the core's own order (rankings).
func arrange(items []dto.BaseItemDto, expr string) {
	if expr == "core" {
		return
	}
	terms := strings.Split(expr, ",")
	for i := len(terms) - 1; i >= 0; i-- { // stable: the first term last
		name, dir, _ := strings.Cut(strings.TrimSpace(terms[i]), ":")
		if j := strings.LastIndexByte(name, '.'); j >= 0 {
			name = name[j+1:] // episode.addedAt
		}
		for _, o := range orderings {
			if o.key != name {
				continue
			}
			if o.by == nil {
				rand.Shuffle(len(items), func(a, b int) { items[a], items[b] = items[b], items[a] })
				break
			}
			if strings.HasPrefix(dir, "desc") {
				sortBy(items, func(a, b dto.BaseItemDto) int { return o.by(b, a) })
			} else {
				sortBy(items, o.by)
			}
			break
		}
	}
}

// --- filters -------------------------------------------------------------------

// field is something lists can be filtered by: the values an item has.
type field struct {
	key, title, kind string
	listed           bool // offered as a list of values
	values           func(dto.BaseItemDto) []string
}

func one(v string) []string {
	if v == "" {
		return nil
	}
	return []string{v}
}

// day is a date's value; a title without the date has none, so that it is
// neither before nor after any.
func day(at int64) []string {
	if at == 0 {
		return nil
	}
	return []string{text(at)}
}

func yesNo(b bool) []string {
	if b {
		return []string{"1"}
	}
	return []string{"0"}
}

func unwatched(it dto.BaseItemDto) bool {
	if it.UserData == nil {
		return true
	}
	if it.UserData.UnplayedItemCount != nil {
		return *it.UserData.UnplayedItemCount > 0
	}
	return !it.UserData.Played
}

// fields are what the core tells of the titles of a list. Who made or played
// in one, and where it is from, it only knows of a single title.
var fields = []field{
	{"genre", "Genre", "string", true, func(it dto.BaseItemDto) []string { return it.Genres }},
	{"year", "Year", "integer", true, func(it dto.BaseItemDto) []string {
		if deref(it.ProductionYear) == 0 {
			return nil
		}
		return []string{strconv.Itoa(*it.ProductionYear)}
	}},
	{"decade", "Decade", "integer", true, func(it dto.BaseItemDto) []string {
		if deref(it.ProductionYear) == 0 {
			return nil
		}
		return []string{strconv.Itoa(*it.ProductionYear / 10 * 10)}
	}},
	{"contentRating", "Content Rating", "string", true, func(it dto.BaseItemDto) []string { return one(it.OfficialRating) }},
	{"studio", "Studio", "string", true, func(it dto.BaseItemDto) []string {
		var out []string
		for _, st := range it.Studios {
			out = append(out, st.Name)
		}
		return out
	}},
	{"unwatched", "Unplayed", "boolean", false, func(it dto.BaseItemDto) []string { return yesNo(unwatched(it)) }},
	{"unwatchedLeaves", "Unplayed", "boolean", false, func(it dto.BaseItemDto) []string { return yesNo(unwatched(it)) }},
	{"inProgress", "In Progress", "boolean", false, func(it dto.BaseItemDto) []string {
		_, _, offset := played(it)
		return yesNo(offset > 0)
	}},
	{"title", "Title", "string", false, func(it dto.BaseItemDto) []string { return []string{it.Name} }},
	{"firstCharacter", "First Letter", "string", false, func(it dto.BaseItemDto) []string { return []string{firstLetter(it)} }},
	{"viewCount", "Plays", "integer", false, func(it dto.BaseItemDto) []string {
		n, _, _ := played(it)
		if it.Type == dto.KindSeries {
			n = max(n, leavesSeen(it, false))
		}
		return []string{strconv.Itoa(n)}
	}},
	{"audienceRating", "Audience Rating", "integer", false, func(it dto.BaseItemDto) []string {
		return one(strconv.FormatFloat(number(it.CommunityRating), 'f', -1, 64))
	}},
	{"duration", "Duration", "integer", false, func(it dto.BaseItemDto) []string { return []string{text(millis(it.RunTimeTicks))} }},
	{"addedAt", "Date Added", "date", false, func(it dto.BaseItemDto) []string { return day(when(it.DateCreated)) }},
	{"lastViewedAt", "Last Played", "date", false, func(it dto.BaseItemDto) []string {
		_, at, _ := played(it)
		return day(at)
	}},
	{"originallyAvailableAt", "Release Date", "date", false, func(it dto.BaseItemDto) []string { return day(when(it.PremiereDate)) }},
}

// queryFields filter lists like fields, but apps do not offer them: the real
// server's rows use them.
var queryFields = []field{
	{"viewOffset", "Progress", "integer", false, func(it dto.BaseItemDto) []string {
		_, _, offset := played(it)
		return []string{text(offset / 10000)}
	}},
	{"viewedOrInProgressLeafCount", "Played or Begun", "integer", false, func(it dto.BaseItemDto) []string {
		return []string{strconv.Itoa(leavesSeen(it, true))}
	}},
}

// leavesSeen counts the episodes of a show that were played, with begunToo
// also a show of which an episode is only begun; anything else counts 1 if
// it was played (or begun).
func leavesSeen(it dto.BaseItemDto, begunToo bool) int {
	count, at, offset := played(it)
	if it.Type != dto.KindSeries && it.Type != dto.KindSeason {
		if count > 0 || begunToo && offset > 0 {
			return 1
		}
		return 0
	}
	total := deref(it.RecursiveItemCount)
	if total == 0 {
		total = deref(it.EpisodeCount)
	}
	seen := 0
	if u := it.UserData; u != nil && u.UnplayedItemCount != nil {
		seen = max(total-*u.UnplayedItemCount, 0)
	} else if u != nil && u.Played {
		seen = total
	}
	if seen == 0 && begunToo && (at > 0 || offset > 0) {
		seen = 1
	}
	return seen
}

func findField(key string) (field, bool) {
	for _, f := range append(fields[:len(fields):len(fields)], queryFields...) {
		if f.key == key {
			return f, true
		}
	}
	return field{}, false
}

// unknownOf are filters of Plex that lists cannot be sorted out by here. They
// find nothing: the whole library would pass for the films of an actor.
var unknownOf = []string{"director", "actor", "writer", "producer", "country", "collection", "label"}

func firstLetter(it dto.BaseItemDto) string {
	for _, c := range strings.ToUpper(sortTitle(it)) {
		if c >= 'A' && c <= 'Z' {
			return string(c)
		}
		return "#"
	}
	return "#"
}
