package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"novastream/models"
)

type tvdbMovie struct {
	ID       int64    `json:"id"`
	Name     string   `json:"name"`
	Overview string   `json:"overview"`
	Year     tvdbYear `json:"year"`
	Score    float64  `json:"score"`
}

type tvdbSeasonType struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type tvdbSeason struct {
	ID       int64          `json:"id"`
	SeriesID int64          `json:"seriesId"`
	Type     tvdbSeasonType `json:"type"`
	Name     string         `json:"name"`
	Number   int            `json:"number"`
	Overview string         `json:"overview"`
	Image    string         `json:"image"`
}

type tvdbEpisode struct {
	ID             int64                    `json:"id"`
	SeriesID       int64                    `json:"seriesId"`
	SeasonID       int64                    `json:"seasonId"`
	SeasonNumber   int                      `json:"seasonNumber"`
	Number         int                      `json:"number"`
	AbsoluteNumber int                      `json:"absoluteNumber"`
	Name           string                   `json:"name"`
	Abbreviation   string                   `json:"abbreviation"`
	Overview       string                   `json:"overview"`
	Aired          string                   `json:"aired"`
	Runtime        int                      `json:"runtime"`
	Image          string                   `json:"image"`
	Translations   []tvdbEpisodeTranslation `json:"translations"`
}

type tvdbEpisodeTranslation struct {
	Language  string `json:"language"`
	Name      string `json:"name"`
	Overview  string `json:"overview"`
	IsPrimary bool   `json:"isPrimary"`
}

type tvdbAlias struct {
	Language string `json:"language"`
	Name     string `json:"name"`
}

type tvdbSeriesTranslation struct {
	Language  string `json:"language"`
	Name      string `json:"name"`
	Overview  string `json:"overview"`
	IsPrimary bool   `json:"isPrimary"`
}

type tvdbOriginalNetwork struct {
	Name    string `json:"name"`
	Country string `json:"country"`
}

type tvdbGenre struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func tvdbGenreNames(genres []tvdbGenre) []string {
	if len(genres) == 0 {
		return nil
	}
	names := make([]string, 0, len(genres))
	for _, g := range genres {
		if g.Name != "" {
			names = append(names, g.Name)
		}
	}
	return names
}

type tvdbSeriesExtendedData struct {
	ID               int64               `json:"id"`
	OriginalLanguage string              `json:"originalLanguage"`
	Name             string              `json:"name"`
	Overview         string              `json:"overview"`
	FirstAired       string              `json:"firstAired"`
	Year             tvdbYear            `json:"year"`
	Network          string              `json:"network"`
	AirsTime         string              `json:"airsTime"`        // e.g. "21:00"
	AirsDays         json.RawMessage     `json:"airsDays"`        // varies: object or array
	OriginalNetwork  tvdbOriginalNetwork `json:"originalNetwork"` // includes name and country code
	Image            string              `json:"image"`
	Poster           string              `json:"poster"`
	Fanart           string              `json:"fanart"`
	Seasons          []tvdbSeason        `json:"seasons"`
	Episodes         []tvdbEpisode       `json:"episodes"`
	Trailers         []tvdbTrailer       `json:"trailers"`
	Artworks         []tvdbArtwork       `json:"artworks"`
	Genres           []tvdbGenre         `json:"genres"`
	RemoteIDs        []struct {
		ID         string `json:"id"`
		Type       int    `json:"type"`
		SourceName string `json:"sourceName"`
	} `json:"remoteIds"`
	Status struct {
		Name string `json:"name"` // "Continuing", "Ended", "Upcoming"
	} `json:"status"`
	// Type indicates the series type from TVDB (e.g., "scripted", "reality", "documentary", "talk_show", "news", "game_show")
	// Used to detect daily shows that use date-based episode naming in scene releases
	Type            string    `json:"type"`
	Tags            []tvdbTag `json:"tags"`
	OriginalCountry string    `json:"originalCountry"`
	Score           float64   `json:"score"`
	tvdbExtendedTranslations
}

// tvdbExtendedTranslations is the translation part of an extended record.
// NameLanguages/OverviewLanguages are always present and list language codes;
// Translations is only populated when the record is requested with
// meta=translations.
type tvdbExtendedTranslations struct {
	NameLanguages     []string                `json:"nameTranslations"`
	OverviewLanguages []string                `json:"overviewTranslations"`
	Translations      tvdbTranslationExtended `json:"translations"`
}

type tvdbTranslationExtended struct {
	NameTranslations     []tvdbTranslationRecord `json:"nameTranslations"`
	OverviewTranslations []tvdbTranslationRecord `json:"overviewTranslations"`
}

type tvdbTranslationRecord struct {
	Language  string `json:"language"`
	Name      string `json:"name"`
	Overview  string `json:"overview"`
	IsPrimary bool   `json:"isPrimary"`
}

// translation returns the embedded translation for lang. embedded reports
// whether the record carried translation records at all; ok whether lang
// was among them.
func (t tvdbExtendedTranslations) translation(lang string) (result tvdbSeriesTranslation, embedded, ok bool) {
	embedded = len(t.Translations.NameTranslations) > 0 || len(t.Translations.OverviewTranslations) > 0
	result.Language = lang
	for _, record := range t.Translations.NameTranslations {
		if strings.EqualFold(record.Language, lang) && strings.TrimSpace(record.Name) != "" {
			result.Name = record.Name
			result.IsPrimary = record.IsPrimary
			ok = true
			break
		}
	}
	for _, record := range t.Translations.OverviewTranslations {
		if strings.EqualFold(record.Language, lang) && strings.TrimSpace(record.Overview) != "" {
			result.Overview = record.Overview
			ok = true
			break
		}
	}
	return result, embedded, ok
}

// listsLanguage reports whether the record advertises a translation in lang.
func (t tvdbExtendedTranslations) listsLanguage(lang string) bool {
	for _, codes := range [][]string{t.NameLanguages, t.OverviewLanguages} {
		for _, code := range codes {
			if strings.EqualFold(code, lang) {
				return true
			}
		}
	}
	return false
}

type tvdbMovieExtendedData struct {
	ID               int64         `json:"id"`
	OriginalLanguage string        `json:"originalLanguage"`
	Name             string        `json:"name"`
	Overview         string        `json:"overview"`
	Year             tvdbYear      `json:"year"`
	Trailers         []tvdbTrailer `json:"trailers"`
	Artworks         []tvdbArtwork `json:"artworks"`
	Genres           []tvdbGenre   `json:"genres"`
	RemoteIDs        []struct {
		ID         string `json:"id"`
		Type       int    `json:"type"`
		SourceName string `json:"sourceName"`
	} `json:"remoteIds"`
	Tags            []tvdbTag `json:"tags"`
	OriginalCountry string    `json:"originalCountry"`
	Score           float64   `json:"score"`
	tvdbExtendedTranslations
}

// tvdbTag represents a tag from TVDB's extended data.
// Tag categories: 1=descriptors, 3=format, 4=era, 7=feel/tone, 11=setting, 13=creatures
type tvdbTag struct {
	ID   int64  `json:"id"`
	Tag  int    `json:"tag"` // category ID
	Name string `json:"name"`
}

type tvdbTrailer struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Language  string `json:"language"`
	Runtime   int    `json:"runtime"`
	Thumbnail string `json:"thumbnail"`
}

// MDBList movie structure
type mdblistMovie struct {
	ID          int    `json:"id"`
	Rank        int    `json:"rank"`
	Adult       int    `json:"adult"`
	Title       string `json:"title"`
	TVDBID      *int64 `json:"tvdbid"`
	IMDBID      string `json:"imdb_id"`
	MediaType   string `json:"mediatype"`
	ReleaseYear int    `json:"release_year"`
}

// MDBList TV show structure (same as movie but with mediatype: "show")
type mdblistTVShow struct {
	ID          int    `json:"id"`
	Rank        int    `json:"rank"`
	Adult       int    `json:"adult"`
	Title       string `json:"title"`
	TVDBID      *int64 `json:"tvdbid"`
	IMDBID      string `json:"imdb_id"`
	MediaType   string `json:"mediatype"`
	ReleaseYear int    `json:"release_year"`
}

// fetchMDBListMovies fetches trending movies from MDBList
func (c *tvdbClient) fetchMDBListMovies() ([]mdblistMovie, error) {
	var movies []mdblistMovie
	if err := c.fetchMDBListJSON("https://mdblist.com/lists/godver3/trending-movies/json", &movies); err != nil {
		return nil, err
	}
	return movies, nil
}

// fetchMDBListTVShows fetches trending TV shows from MDBList
func (c *tvdbClient) fetchMDBListTVShows() ([]mdblistTVShow, error) {
	var tvShows []mdblistTVShow
	if err := c.fetchMDBListJSON("https://mdblist.com/lists/godver3/trending-shows/json", &tvShows); err != nil {
		return nil, err
	}
	return tvShows, nil
}

// fetchMDBListJSON fetches and decodes JSON from an MDBList URL with a 15-second
// timeout and one retry on server errors (500+/524 Cloudflare timeouts).
func (c *tvdbClient) fetchMDBListJSON(url string, dest any) error {
	return c.fetchMDBListJSONContext(context.Background(), url, dest)
}

func (c *tvdbClient) fetchMDBListJSONContext(parent context.Context, url string, dest any) error {
	backoff := 500 * time.Millisecond
	var lastErr error

	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := sleepWithContext(parent, backoff); err != nil {
				return err
			}
		}

		ctx, cancel := context.WithTimeout(parent, 15*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			cancel()
			return err
		}

		resp, err := c.httpc.Do(req)
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("mdblist http error: %w", err)
			log.Printf("[mdblist] fetch error (attempt %d/2) url=%s: %v", attempt+1, url, err)
			continue
		}

		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			resp.Body.Close()
			cancel()
			lastErr = fmt.Errorf("mdblist request failed: %s", resp.Status)
			log.Printf("[mdblist] server error (attempt %d/2) url=%s: %s", attempt+1, url, resp.Status)
			continue
		}

		if resp.StatusCode >= 300 {
			resp.Body.Close()
			cancel()
			return fmt.Errorf("mdblist request failed: %s", resp.Status)
		}

		err = json.NewDecoder(resp.Body).Decode(dest)
		resp.Body.Close()
		cancel()
		if err != nil {
			return fmt.Errorf("mdblist decode error: %w", err)
		}
		return nil
	}

	return lastErr
}

// mdblistItem is a generic MDBList item that works for both movies and TV shows
type mdblistItem struct {
	ID          int    `json:"id"`
	Rank        int    `json:"rank"`
	Adult       int    `json:"adult"`
	Title       string `json:"title"`
	TVDBID      *int64 `json:"tvdbid"`
	TMDBID      *int64 `json:"tmdb_id"`
	IMDBID      string `json:"imdb_id"`
	MediaType   string `json:"mediatype"` // "movie" or "show"
	ReleaseYear int    `json:"release_year"`
	// Base metadata attached by the MDBList list API (absent from public JSON).
	PosterURL   string          `json:"posterUrl,omitempty"`
	Overview    string          `json:"overview,omitempty"`
	Genres      []string        `json:"genreNames,omitempty"`
	ReleaseDate string          `json:"releaseDate,omitempty"`
	Runtime     int             `json:"runtimeMinutes,omitempty"`
	Ratings     []models.Rating `json:"mdblistRatings,omitempty"`
}

// normalizePublicMDBListItems fills TMDB IDs for public list JSON, whose "id"
// field is the TMDB ID (it never sends tmdb_id). ID is kept unchanged.
func normalizePublicMDBListItems(items []mdblistItem) {
	for i := range items {
		if items[i].TMDBID == nil && items[i].ID > 0 {
			id := int64(items[i].ID)
			items[i].TMDBID = &id
		}
	}
}

// FetchMDBListCustom fetches items from a custom MDBList URL
func (c *tvdbClient) FetchMDBListCustom(listURL string) ([]mdblistItem, error) {
	var items []mdblistItem
	if err := c.fetchMDBListJSON(resolveStreamingListURL(listURL), &items); err != nil {
		return nil, err
	}
	return items, nil
}
