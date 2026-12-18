package metadata

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"

	"novastream/models"
)

type tmdbMovieOrigin struct {
	OriginCountry       []string `json:"origin_country"`
	ProductionCountries []struct {
		Code string `json:"iso_3166_1"`
	} `json:"production_countries"`
}

type cachedMovieOrigin struct {
	Country string `json:"country"`
}

// enrichMovieOriginCountry fills Title.CountryCode for a TMDB movie. TMDB's
// trending results carry origin_country for TV only, so movies need their
// details; a movie's origin never changes, so the answer is cached per ID.
func (s *Service) enrichMovieOriginCountry(ctx context.Context, title *models.Title) {
	if title == nil || title.TMDBID <= 0 || strings.TrimSpace(title.CountryCode) != "" {
		return
	}
	if s.tmdb == nil || !s.tmdb.isConfigured() {
		return
	}
	cacheID := cacheKey("tmdb", "movie", "origin", "v1", strconv.FormatInt(title.TMDBID, 10))
	var cached cachedMovieOrigin
	if ok, _ := s.cache.get(cacheID, &cached); ok {
		title.CountryCode = cached.Country
		return
	}
	var payload tmdbMovieOrigin
	endpoint := fmt.Sprintf("%s/movie/%d?api_key=%s", tmdbBaseURL, title.TMDBID, s.tmdb.apiKey)
	if err := s.tmdb.doGET(ctx, endpoint, &payload); err != nil {
		log.Printf("[topten] movie origin lookup failed tmdbId=%d: %v", title.TMDBID, err)
		return
	}
	country := ""
	if len(payload.OriginCountry) > 0 {
		country = payload.OriginCountry[0]
	} else if len(payload.ProductionCountries) > 0 {
		country = payload.ProductionCountries[0].Code
	}
	country = strings.ToUpper(strings.TrimSpace(country))
	_ = s.cache.set(cacheID, cachedMovieOrigin{Country: country})
	title.CountryCode = country
}
