package handlers

import (
	"strings"

	"novastream/config"
	"novastream/models"
)

const topTenShelfID = "top-ten"

// Movie release filters for the Top 10 shelf.
const (
	topTenReleaseHome       = "home"       // home (digital/physical/TV) release only — the default
	topTenReleaseTheatrical = "theatrical" // home or theatrical release
	topTenReleaseAny        = "any"        // no shelf-level release filter
)

// topTenShelfConfig returns the effective Top 10 shelf configuration for a
// profile: the global shelf, with each content control the profile sets
// overriding it. Profiles carry full copies of every shelf (for order and
// visibility), so an unset profile field inherits rather than meaning "all".
func topTenShelfConfig(cfg *config.Manager, userSettings userSettingsProvider, userID string) config.ShelfConfig {
	effective := config.ShelfConfig{ID: topTenShelfID}
	if cfg != nil {
		if settings, err := cfg.Load(); err == nil {
			if shelf, ok := findShelf(settings.HomeShelves.Shelves, topTenShelfID); ok {
				effective = shelf
			}
		}
	}
	if userSettings == nil || strings.TrimSpace(userID) == "" {
		return effective
	}
	settings, err := userSettings.Get(userID)
	if err != nil || settings == nil {
		return effective
	}
	profile, ok := findShelf(settings.HomeShelves.Shelves, topTenShelfID)
	if !ok {
		return effective
	}
	if len(profile.OriginCountries) > 0 {
		effective.OriginCountries = profile.OriginCountries
		effective.OriginCountryMode = profile.OriginCountryMode
	}
	if len(profile.OriginalLanguages) > 0 {
		effective.OriginalLanguages = profile.OriginalLanguages
		effective.OriginalLanguageMode = profile.OriginalLanguageMode
	}
	if strings.TrimSpace(profile.MovieReleaseFilter) != "" {
		effective.MovieReleaseFilter = profile.MovieReleaseFilter
	}
	return effective
}

func findShelf(shelves []config.ShelfConfig, id string) (config.ShelfConfig, bool) {
	for _, shelf := range shelves {
		if shelf.ID == id {
			return shelf, true
		}
	}
	return config.ShelfConfig{}, false
}

func normalizeTopTenReleaseFilter(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case topTenReleaseTheatrical:
		return topTenReleaseTheatrical
	case topTenReleaseAny:
		return topTenReleaseAny
	default:
		return topTenReleaseHome
	}
}

// filterTopTenCandidates applies the Top 10 shelf's content controls and the
// profile's unreleased-in-lists visibility to the ordered candidate pool.
// The global toggles can only narrow the shelf: hiding unreleased movies
// removes titles without a home release, except that a shelf set to
// "theatrical" counts a theatrical release as released.
func filterTopTenCandidates(items []models.TrendingItem, shelf config.ShelfConfig, policy unreleasedVisibilityPolicy) []models.TrendingItem {
	release := normalizeTopTenReleaseFilter(shelf.MovieReleaseFilter)
	countries := codeSet(shelf.OriginCountries)
	languages := codeSet(shelf.OriginalLanguages)
	excludeCountries := strings.EqualFold(strings.TrimSpace(shelf.OriginCountryMode), "exclude")
	excludeLanguages := strings.EqualFold(strings.TrimSpace(shelf.OriginalLanguageMode), "exclude")

	out := make([]models.TrendingItem, 0, len(items))
	for _, item := range items {
		title := item.Title
		if len(countries) > 0 && !codeAllowed(countries, title.CountryCode, excludeCountries) {
			continue
		}
		if len(languages) > 0 && !codeAllowed(languages, topTenTitleLanguage(title), excludeLanguages) {
			continue
		}
		if isMovieTitle(title) && release != topTenReleaseAny {
			// Same released test as the visibility toggles: full release
			// windows when present, else the status/year fallback.
			released := movieReleaseUnknown(title) || titleMovieReleasedForUnreleasedVisibility(title)
			theatrical := strings.TrimSpace(title.Status) == models.MovieReleaseStatusTheatrical
			if !released {
				if release == topTenReleaseTheatrical && theatrical {
					out = append(out, item)
				}
				continue
			}
		}
		if !titleAllowedByUnreleasedVisibility(title, policy) {
			continue
		}
		out = append(out, item)
	}
	return out
}

// movieReleaseUnknown reports a movie with no release data at all. The
// service annotates every Top 10 candidate, so this only covers sources that
// return bare titles; those are kept rather than guessed unreleased.
func movieReleaseUnknown(title models.Title) bool {
	status := strings.TrimSpace(title.Status)
	return (status == "" || status == models.MovieReleaseStatusUnknown) &&
		title.Year == 0 && strings.TrimSpace(title.ReleaseDate) == "" &&
		len(title.Releases) == 0 && title.Theatrical == nil && title.HomeRelease == nil
}

func isMovieTitle(title models.Title) bool {
	return strings.EqualFold(strings.TrimSpace(title.MediaType), "movie")
}

func topTenTitleLanguage(title models.Title) string {
	if lang := strings.TrimSpace(title.OriginalLanguage); lang != "" {
		return lang
	}
	return title.Language
}

func codeSet(codes []string) map[string]struct{} {
	set := make(map[string]struct{}, len(codes))
	for _, code := range codes {
		if code = strings.ToLower(strings.TrimSpace(code)); code != "" {
			set[code] = struct{}{}
		}
	}
	return set
}

// codeAllowed reports whether a title's code passes an include/exclude list.
// A title with no known code is kept by an exclude list and dropped by an
// include list.
func codeAllowed(set map[string]struct{}, code string, exclude bool) bool {
	code = strings.ToLower(strings.TrimSpace(code))
	_, listed := set[code]
	if code == "" {
		return exclude
	}
	if exclude {
		return !listed
	}
	return listed
}
