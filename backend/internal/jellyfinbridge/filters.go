package jellyfinbridge

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// itemFilters are the /Items filters beyond the basic ones in itemQuery
// (Jellyfin's ItemsController parameters). Filters the bridge has data for
// are applied; a filter it cannot evaluate (resolution, subtitles, tags,
// likes, ...) is recorded in Unsupported, and the query then matches nothing:
// an unfiltered list would claim every item matches.
type itemFilters struct {
	MediaTypes           []string
	ImageTypes           []string
	OfficialRatings      []string
	MinRatingAge         *int // MinOfficialRating as an age (ratingAge)
	MaxRatingAge         *int
	ExcludeIDs           []string
	LocationTypes        []string
	ExcludeLocationTypes []string
	NameStartsOrGreater  string
	MinCommunityRating   *float64
	MinCriticRating      *float64
	MinPremiereDate      *time.Time
	MaxPremiereDate      *time.Time
	IsFolder             *bool // Filters=IsFolder / IsNotFolder
	HasOverview          *bool
	HasOfficialRating    *bool
	HasImdbID            *bool
	HasTmdbID            *bool
	HasTvdbID            *bool
	IndexNumber          *int
	ParentIndexNumber    *int
	MinIndexNumber       *int
	// Programme kinds (Live TV search rows); movies and series count as
	// movies and series.
	IsMovie, IsSeries, IsNews, IsKids, IsSports *bool
	// Unsupported names the first requested filter the bridge has no data
	// for ("" when there is none).
	Unsupported string
}

func parseItemFilters(r *http.Request) itemFilters {
	f := itemFilters{
		MediaTypes:           queryList(r, "MediaTypes"),
		ImageTypes:           queryList(r, "ImageTypes"),
		OfficialRatings:      splitPipes(queryList(r, "OfficialRatings")),
		MinRatingAge:         ratingAgeOf(queryValue(r, "MinOfficialRating")),
		MaxRatingAge:         ratingAgeOf(queryValue(r, "MaxOfficialRating")),
		ExcludeIDs:           queryList(r, "ExcludeItemIds"),
		LocationTypes:        queryList(r, "LocationTypes"),
		ExcludeLocationTypes: queryList(r, "ExcludeLocationTypes"),
		NameStartsOrGreater:  queryValue(r, "NameStartsWithOrGreater"),
		MinCommunityRating:   queryFloat(r, "MinCommunityRating"),
		MinCriticRating:      queryFloat(r, "MinCriticRating"),
		MinPremiereDate:      parseDate(queryValue(r, "MinPremiereDate")),
		MaxPremiereDate:      parseDate(queryValue(r, "MaxPremiereDate")),
		HasOverview:          queryBoolPtr(r, "HasOverview"),
		HasOfficialRating:    firstBoolPtr(queryBoolPtr(r, "HasOfficialRating"), queryBoolPtr(r, "HasParentalRating")),
		HasImdbID:            queryBoolPtr(r, "HasImdbId"),
		HasTmdbID:            queryBoolPtr(r, "HasTmdbId"),
		HasTvdbID:            queryBoolPtr(r, "HasTvdbId"),
		IndexNumber:          queryIntPtr(r, "IndexNumber"),
		ParentIndexNumber:    queryIntPtr(r, "ParentIndexNumber"),
		MinIndexNumber:       queryIntPtr(r, "MinIndexNumber"),
		IsMovie:              queryBoolPtr(r, "IsMovie"),
		IsSeries:             queryBoolPtr(r, "IsSeries"),
		IsNews:               queryBoolPtr(r, "IsNews"),
		IsKids:               queryBoolPtr(r, "IsKids"),
		IsSports:             queryBoolPtr(r, "IsSports"),
	}
	for _, filter := range queryList(r, "Filters") {
		switch strings.ToLower(filter) {
		case "isfolder":
			f.IsFolder = boolPtr(true)
		case "isnotfolder":
			f.IsFolder = boolPtr(false)
		case "likes", "dislikes":
			f.unsupported(filter) // there are no ratings or likes
		}
	}
	// Stream details are only known once a release is picked at playback.
	for _, name := range []string{"IsHD", "Is4K", "Is3D", "HasSubtitles", "HasTrailer", "MinWidth", "MinHeight", "MaxWidth", "MaxHeight", "Person"} {
		if queryValue(r, name) != "" {
			f.unsupported(name)
		}
	}
	for _, name := range []string{"Tags", "AudioLanguages", "SubtitleLanguages"} {
		if len(queryList(r, name)) > 0 {
			f.unsupported(name)
		}
	}
	// Items have none of these (no extras, no missing or unaired entries, no
	// locked metadata): asking for them matches nothing, asking for items
	// without them matches everything.
	for _, name := range []string{"HasSpecialFeature", "HasThemeSong", "HasThemeVideo", "IsMissing", "IsUnaired", "IsPlaceHolder", "IsLocked"} {
		if v, ok := queryBool(r, name); ok && v {
			f.unsupported(name)
		}
	}
	if types := queryList(r, "VideoTypes"); len(types) > 0 && !containsFold(types, "VideoFile") {
		f.unsupported("VideoTypes")
	}
	// Filmographies are acting credits.
	if types := queryList(r, "PersonTypes"); len(types) > 0 && !containsFold(types, "Actor") && !containsFold(types, "GuestStar") {
		f.unsupported("PersonTypes")
	}
	return f
}

func (f *itemFilters) unsupported(name string) {
	if f.Unsupported == "" {
		f.Unsupported = name
	}
}

// match applies the filters to one item.
func (f itemFilters) match(item dto.BaseItemDto) bool {
	if len(f.MediaTypes) > 0 && !containsFold(f.MediaTypes, firstNonEmpty(item.MediaType, dto.MediaTypeUnknown)) {
		return false
	}
	if f.IsFolder != nil && (item.IsFolder != nil && *item.IsFolder) != *f.IsFolder {
		return false
	}
	if len(f.ExcludeIDs) > 0 && containsFold(normalizeIDs(f.ExcludeIDs), item.ID) {
		return false
	}
	if len(f.LocationTypes) > 0 && !containsFold(f.LocationTypes, item.LocationType) {
		return false
	}
	if len(f.ExcludeLocationTypes) > 0 && containsFold(f.ExcludeLocationTypes, item.LocationType) {
		return false
	}
	if len(f.OfficialRatings) > 0 && !containsFold(f.OfficialRatings, item.OfficialRating) {
		return false
	}
	// Unrated items pass a maximum (jellyfin-web asks MaxOfficialRating for
	// its backdrops), never a minimum.
	if age := ratingAgeOf(item.OfficialRating); f.MaxRatingAge != nil && age != nil && *age > *f.MaxRatingAge {
		return false
	}
	if age := ratingAgeOf(item.OfficialRating); f.MinRatingAge != nil && (age == nil || *age < *f.MinRatingAge) {
		return false
	}
	if len(f.ImageTypes) > 0 && !hasAnyImage(item, f.ImageTypes) {
		return false
	}
	if f.NameStartsOrGreater != "" && strings.ToLower(item.SortName) < strings.ToLower(f.NameStartsOrGreater) {
		return false
	}
	if f.MinCommunityRating != nil && (item.CommunityRating == nil || *item.CommunityRating < *f.MinCommunityRating) {
		return false
	}
	if f.MinCriticRating != nil && (item.CriticRating == nil || *item.CriticRating < *f.MinCriticRating) {
		return false
	}
	if f.MinPremiereDate != nil && (item.PremiereDate == nil || item.PremiereDate.Before(*f.MinPremiereDate)) {
		return false
	}
	if f.MaxPremiereDate != nil && (item.PremiereDate == nil || item.PremiereDate.After(*f.MaxPremiereDate)) {
		return false
	}
	if !boolMatches(f.HasOverview, item.Overview != "") || !boolMatches(f.HasOfficialRating, item.OfficialRating != "") {
		return false
	}
	if !boolMatches(f.HasImdbID, item.ProviderIDs["Imdb"] != "") || !boolMatches(f.HasTmdbID, item.ProviderIDs["Tmdb"] != "") || !boolMatches(f.HasTvdbID, item.ProviderIDs["Tvdb"] != "") {
		return false
	}
	if !intMatches(f.IndexNumber, item.IndexNumber) || !intMatches(f.ParentIndexNumber, item.ParentIndexNumber) {
		return false
	}
	if f.MinIndexNumber != nil && (item.IndexNumber == nil || *item.IndexNumber < *f.MinIndexNumber) {
		return false
	}
	isMovie, isSeries := item.IsMovie, item.IsSeries
	switch item.Type {
	case dto.KindMovie:
		isMovie = boolPtr(true)
	case dto.KindSeries, dto.KindSeason, dto.KindEpisode:
		isSeries = boolPtr(true)
	}
	for _, flag := range []struct{ want, have *bool }{{f.IsMovie, isMovie}, {f.IsSeries, isSeries}, {f.IsNews, item.IsNews}, {f.IsKids, item.IsKids}, {f.IsSports, item.IsSports}} {
		if flag.want != nil && (flag.have != nil && *flag.have) != *flag.want {
			return false
		}
	}
	return true
}

func hasAnyImage(item dto.BaseItemDto, types []string) bool {
	for _, t := range types {
		if strings.EqualFold(t, dto.ImageBackdrop) && len(item.BackdropImageTags) > 0 {
			return true
		}
		for have := range item.ImageTags {
			if strings.EqualFold(have, t) {
				return true
			}
		}
	}
	return false
}

func boolMatches(want *bool, have bool) bool { return want == nil || *want == have }

func intMatches(want, have *int) bool { return want == nil || (have != nil && *have == *want) }

func normalizeIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if n := normalizeID(id); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func queryBoolPtr(r *http.Request, name string) *bool {
	if v, ok := queryBool(r, name); ok {
		return &v
	}
	return nil
}

func firstBoolPtr(values ...*bool) *bool {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

func queryIntPtr(r *http.Request, name string) *int {
	if v := strings.TrimSpace(queryValue(r, name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return &n
		}
	}
	return nil
}

func queryFloat(r *http.Request, name string) *float64 {
	if v := strings.TrimSpace(queryValue(r, name)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return &f
		}
	}
	return nil
}

// maxExpandedSeries bounds the series a list expands into episodes (each
// needs the series' episode list); seriesFetchParallel bounds how many are
// fetched at once.
const (
	maxExpandedSeries   = 50
	seriesFetchParallel = 4
)

// expandsSeries reports a list query that plays the list: its playable
// items, recursively. jellyfin-web asks Filters=IsNotFolder, Android TV
// IncludeItemTypes=Episode,Movie,Video.
func (q itemQuery) expandsSeries() bool {
	if !q.Recursive {
		return false
	}
	if q.IsFolder != nil && !*q.IsFolder {
		return true
	}
	return typeListHas(q.IncludeTypes, dto.KindEpisode) && !typeListHas(q.IncludeTypes, dto.KindSeries)
}

// withSeriesEpisodes replaces the series among items by their episodes; in
// Jellyfin a series in a collection contributes its episodes, not itself.
func (s *Server) withSeriesEpisodes(ctx context.Context, u *userState, items []dto.BaseItemDto) []dto.BaseItemDto {
	episodes := make([][]dto.BaseItemDto, len(items))
	if u != nil {
		u.load() // before the goroutines share it
	}
	sem := make(chan struct{}, seriesFetchParallel)
	var wg sync.WaitGroup
	expanded := 0
	for i, item := range items {
		if item.Type != dto.KindSeries {
			continue
		}
		ref, ok := s.ids.get(item.ID)
		if !ok || ref.Kind != refSeries || expanded >= maxExpandedSeries {
			continue
		}
		expanded++
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, ref itemRef) {
			defer func() { <-sem; wg.Done() }()
			episodes[i] = s.seriesEpisodes(ctx, u, s.seriesRefFrom(titleFromRef(ref)), -1)
		}(i, ref)
	}
	wg.Wait()
	out := make([]dto.BaseItemDto, 0, len(items))
	for i, item := range items {
		if item.Type != dto.KindSeries {
			out = append(out, item)
			continue
		}
		out = append(out, episodes[i]...)
	}
	return out
}

// ratingAges orders the certifications mediastorm's metadata carries (US
// film and TV ratings, German FSK) by the age they admit, as Jellyfin's
// rating scores do.
var ratingAges = map[string]int{
	"G": 0, "TV-Y": 0, "TV-G": 0, "FSK 0": 0, "FSK0": 0, "0": 0,
	"TV-Y7": 7, "TV-Y7-FV": 7, "FSK 6": 6, "FSK6": 6, "6": 6,
	"PG": 10, "TV-PG": 10,
	"FSK 12": 12, "FSK12": 12, "12": 12,
	"PG-13": 13, "TV-14": 14,
	"FSK 16": 16, "FSK16": 16, "16": 16,
	"R": 17, "TV-MA": 17,
	"NC-17": 18, "FSK 18": 18, "FSK18": 18, "18": 18,
}

// ratingAgeOf is a certification's age, nil when it is unknown.
func ratingAgeOf(rating string) *int {
	rating = strings.ToUpper(strings.TrimSpace(rating))
	rating = strings.TrimPrefix(rating, "DE-")
	if age, ok := ratingAges[rating]; ok {
		return &age
	}
	return nil
}
