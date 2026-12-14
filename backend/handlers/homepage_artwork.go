package handlers

import (
	"context"
	"strconv"
	"strings"

	"novastream/models"
)

func (h *HomepageHandler) fetchShelfArtworkDetails(ctx context.Context, progress *models.PlaybackProgress) shelfArtwork {
	if h.metadataService == nil || progress == nil {
		return shelfArtwork{}
	}

	// Parse external IDs
	var tmdbID, tvdbID int64
	var imdbID string
	if id, ok := progress.ExternalIDs["tmdb"]; ok && id != "" {
		if parsed, err := strconv.ParseInt(id, 10, 64); err == nil {
			tmdbID = parsed
		}
	}
	if id, ok := progress.ExternalIDs["tvdb"]; ok && id != "" {
		if parsed, err := strconv.ParseInt(id, 10, 64); err == nil {
			tvdbID = parsed
		}
	}
	if id, ok := progress.ExternalIDs["imdb"]; ok && id != "" {
		imdbID = id
	}

	switch strings.ToLower(progress.MediaType) {
	case "movie":
		query := models.MovieDetailsQuery{
			Name:   progress.MovieName,
			Year:   progress.Year,
			IMDBID: imdbID,
			TMDBID: tmdbID,
			TVDBID: tvdbID,
		}
		if title, err := h.metadataService.MovieDetails(ctx, query); err == nil && title != nil {
			return shelfArtworkFromTitle(*title)
		}
	case "episode":
		query := models.SeriesDetailsQuery{
			Name:   progress.SeriesName,
			TMDBID: tmdbID,
			TVDBID: tvdbID,
		}
		if details, err := h.metadataService.SeriesDetails(ctx, query); err == nil && details != nil {
			return shelfArtworkFromTitle(details.Title)
		}
	}

	return shelfArtwork{}
}

func shelfArtworkFromTitle(title models.Title) shelfArtwork {
	art := shelfArtwork{certification: title.Certification}
	if title.Poster != nil {
		art.posterURL = title.Poster.URL
	}
	if title.Backdrop != nil {
		art.backdropURL = title.Backdrop.URL
	}
	return art
}
