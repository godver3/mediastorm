package handlers

import (
	"context"
	"strings"
	"testing"

	"novastream/models"
)

func TestAnimeDecisionReasons(t *testing.T) {
	cases := []struct {
		title  models.Title
		anime  bool
		reason string
	}{
		{models.Title{Genres: []string{"Anime"}}, true, "genre Anime"},
		{models.Title{Genres: []string{"Animation"}, Language: "ja"}, true, "original language ja"},
		{models.Title{Genres: []string{"Animation"}, OriginalName: "進撃の巨人"}, true, "original title"},
		{models.Title{Genres: []string{"Animation"}, AirsTimezone: "Asia/Tokyo"}, true, "airs in Asia/Tokyo"},
		{models.Title{Genres: []string{"Animation"}, Language: "en"}, false, "without East Asian origin"},
		{models.Title{Genres: []string{"Animation"}, Language: "deu", OriginalLanguage: "ja"}, true, "original language ja"},
		{models.Title{Genres: []string{"Drama"}, Language: "ja"}, false, "no Anime or Animation genre"},
	}
	for _, c := range cases {
		anime, reason := animeDecision(&c.title)
		if anime != c.anime || !strings.Contains(reason, c.reason) {
			t.Errorf("%+v: anime=%v %q, want %v containing %q", c.title, anime, reason, c.anime, c.reason)
		}
	}
	if anime, _ := animeDecision(nil); anime {
		t.Error("no metadata is not anime")
	}
}

// Prequeue and search take the original language from the metadata service,
// not the title's metadata language.
func TestWithOriginalLanguage(t *testing.T) {
	title := &models.Title{ID: "tvdb:movie:128", Language: "deu"}
	got := withOriginalLanguage(t.Context(), fixedOriginalLanguage("en"), title)
	if got.OriginalLanguage != "en" || got.Language != "deu" || title.OriginalLanguage != "" {
		t.Fatalf("got %+v (input %+v)", got, title)
	}
	// A service that cannot tell leaves what the title carries.
	if got := withOriginalLanguage(t.Context(), struct{}{}, &models.Title{OriginalLanguage: " ja "}); got.OriginalLanguage != "ja" {
		t.Fatalf("without resolver = %q", got.OriginalLanguage)
	}
	if withOriginalLanguage(t.Context(), nil, nil) != nil {
		t.Fatal("nil title")
	}
	// Anime detection sees it.
	anime := withOriginalLanguage(t.Context(), fixedOriginalLanguage("ja"), &models.Title{Genres: []string{"Animation"}, Language: "deu"})
	if ok, _ := animeDecision(anime); !ok {
		t.Fatal("Japanese animation with German metadata not detected as anime")
	}
}

type fixedOriginalLanguage string

func (f fixedOriginalLanguage) OriginalLanguage(context.Context, *models.Title) string {
	return string(f)
}
