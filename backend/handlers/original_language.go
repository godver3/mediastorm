package handlers

import (
	"context"
	"strings"

	"novastream/models"
)

// originalLanguageResolver is the metadata service's cached lookup of the
// language a title was made in (metadata.Service.OriginalLanguage).
type originalLanguageResolver interface {
	OriginalLanguage(ctx context.Context, title *models.Title) string
}

// withOriginalLanguage returns a copy of title with OriginalLanguage set
// through svc when it can tell. Language is the metadata language for TVDB
// titles, so release ranking and anime detection must not take it for the
// original language.
func withOriginalLanguage(ctx context.Context, svc any, title *models.Title) *models.Title {
	if title == nil {
		return nil
	}
	out := *title
	if resolver, ok := svc.(originalLanguageResolver); ok {
		out.OriginalLanguage = resolver.OriginalLanguage(ctx, title)
	}
	out.OriginalLanguage = strings.TrimSpace(out.OriginalLanguage)
	return &out
}
