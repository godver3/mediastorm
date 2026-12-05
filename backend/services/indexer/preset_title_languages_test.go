package indexer

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"novastream/config"
	"novastream/internal/arr"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/qualityprofiles"
)

type localizedTitleMetadata struct {
	mockMetadataWithAliases
	titles map[string]string // language -> title
}

func (m localizedTitleMetadata) ResolveSearchTitle(_ context.Context, _, _ string, _ int, _, lang string) (*models.Title, error) {
	if name, ok := m.titles[lang]; ok {
		return &models.Title{Name: name}, nil
	}
	return nil, nil
}

// A preset that prefers German releases searches the German title even when
// the profile shows English metadata.
func TestPresetLanguagesAreSearched(t *testing.T) {
	svc := &Service{metadata: &localizedTitleMetadata{titles: map[string]string{
		"eng": "Harry Potter and the Order of the Phoenix",
		"deu": "Harry Potter und der Orden des Phönix",
	}}}
	opts := SearchOptions{Query: "Harry Potter and the Order of the Phoenix", MediaType: "movie", Year: 2007,
		AlternateTitles: []string{"Harry Potter 5", "Harry Potter Year 5", "Harry Potter i l'ordre del fènix"}}

	search, _, _ := svc.resolveSearchTitles(t.Context(), opts, "eng", nil, 3)
	if slices.Contains(search, "Harry Potter und der Orden des Phönix") {
		t.Fatalf("German title searched without a German preset: %v", search)
	}

	profile := arr.Profile{App: arr.AppRadarr, Name: "German", Items: []arr.ProfileItem{{Name: "Bluray-1080p", Allowed: true}},
		FormatScores: map[string]int{"german": 10000, "french": -100}}
	formats := []arr.CustomFormat{
		{TrashID: "german", Name: "German", Specifications: []arr.Specification{
			{Name: "German", Implementation: arr.SpecLanguage, Required: true, Fields: map[string]any{"value": 4}},
		}},
		{TrashID: "french", Name: "French", Specifications: []arr.Specification{
			{Name: "French", Implementation: arr.SpecLanguage, Required: true, Fields: map[string]any{"value": 2}},
		}},
	}
	ev, errs := arr.NewEvaluator(profile, formats)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	opts.activePreset, opts.presetResolved = &qualityprofiles.Active{Name: "German", App: arr.AppRadarr, Evaluator: ev}, true
	languages := svc.presetTitleLanguages(t.Context(), opts, config.Settings{})
	if !reflect.DeepEqual(languages, []string{"deu"}) {
		t.Fatalf("preset title languages = %v, want [deu]", languages)
	}

	search, identities, required := svc.resolveSearchTitles(t.Context(), opts, "eng", languages, 3)
	// The German title and its spelled-out umlauts come first within the
	// alternate budget; they are not required searches.
	if want := []string{"Harry Potter und der Orden des Phönix", "Harry Potter und der Orden des Phoenix", "Harry Potter 5"}; !reflect.DeepEqual(search, want) || len(required) != 0 {
		t.Fatalf("search=%v required=%v, want %v and none required", search, required, want)
	}
	// A budget of one keeps to it.
	if search, _, _ := svc.resolveSearchTitles(t.Context(), opts, "eng", languages, 1); len(search) != 1 {
		t.Fatalf("budget 1 searched %v", search)
	}
	if !slices.Contains(identities, "Harry Potter und der Orden des Phönix") {
		t.Fatalf("German title missing from filter titles: %v", identities)
	}
	queries := buildSearchQueries(opts, debrid.ParseQueryWithYear(opts.Query, opts.Year), search)
	if !slices.Contains(queries, "Harry Potter und der Orden des Phoenix 2007") {
		t.Fatalf("no query with the spelled-out umlaut: %v", queries)
	}

	opts.activePreset = nil
	if got := svc.presetTitleLanguages(t.Context(), opts, config.Settings{}); got != nil {
		t.Fatalf("no preset: %v", got)
	}
}

// The preset's languages are capped after the metadata language and
// English, which are searched anyway; titles in another script only
// identify releases.
func TestPresetLanguagesCapAndScript(t *testing.T) {
	svc := &Service{metadata: &localizedTitleMetadata{titles: map[string]string{
		"eng": "Spirited Away",
		"fra": "Le Voyage de Chihiro",
		"deu": "Chihiros Reise ins Zauberland",
		"jpn": "千と千尋の神隠し",
	}}}
	opts := SearchOptions{Query: "Spirited Away", MediaType: "movie", Year: 2001}
	search, identities, _ := svc.resolveSearchTitles(t.Context(), opts, "eng", []string{"eng", "fra", "deu"}, 3)
	if !slices.Contains(search, "Le Voyage de Chihiro") || !slices.Contains(search, "Chihiros Reise ins Zauberland") {
		t.Fatalf("English used up the preset languages: %v", search)
	}
	search, identities, _ = svc.resolveSearchTitles(t.Context(), opts, "eng", []string{"jpn"}, 3)
	if slices.Contains(search, "千と千尋の神隠し") || !slices.Contains(identities, "千と千尋の神隠し") {
		t.Fatalf("Japanese title: search=%v identities=%v", search, identities)
	}
}
