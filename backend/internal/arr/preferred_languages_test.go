package arr

import (
	"reflect"
	"testing"
)

func TestPreferredLanguages(t *testing.T) {
	formats := append(testFormats(),
		CustomFormat{TrashID: "french", Name: "French", Specifications: []Specification{
			spec("f", SpecLanguage, false, true, map[string]any{"value": 2}),
		}},
		CustomFormat{TrashID: "not-english", Name: "Not English", Specifications: []Specification{
			spec("e", SpecLanguage, false, true, map[string]any{"value": 1, "exceptLanguage": true}),
		}},
		CustomFormat{TrashID: "no-italian", Name: "No Italian", Specifications: []Specification{
			spec("i", SpecLanguage, true, true, map[string]any{"value": 5}),
		}},
		CustomFormat{TrashID: "spanish", Name: "Spanish", Specifications: []Specification{
			spec("s", SpecLanguage, false, true, map[string]any{"value": 3}),
		}},
	)
	evaluate := func(scores map[string]int) []Language {
		t.Helper()
		p := testProfile()
		p.FormatScores = scores
		ev, errs := NewEvaluator(p, formats)
		if len(errs) > 0 {
			t.Fatal(errs)
		}
		return ev.PreferredLanguages()
	}

	// By score; "Original", "other than English", negated conditions and
	// penalised languages are not preferences.
	got := evaluate(map[string]int{"german": 1000, "ger-dl": 500, "french": 2000, "not-english": 50, "no-italian": 50, "spanish": -100})
	if want := []Language{"French", "German"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("PreferredLanguages = %v, want %v", got, want)
	}
	// A language only some formats penalise is still preferred by the others.
	got = evaluate(map[string]int{"german": -1000, "ger-dl": 500})
	if want := []Language{"German"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("PreferredLanguages = %v, want %v", got, want)
	}
	if got := evaluate(map[string]int{"bad": -10000}); len(got) != 0 {
		t.Fatalf("PreferredLanguages without language formats = %v", got)
	}
	if got := (*Evaluator)(nil).PreferredLanguages(); got != nil {
		t.Fatalf("nil evaluator = %v", got)
	}
}
