package config

import "testing"

func TestUsenetPoolSettingsNormalized(t *testing.T) {
	def := DefaultUsenetPoolSettings()
	got := UsenetPoolSettings{LoadMode: " Balanced", MaxMissingInARow: 99, MaxMissingPerFile: -3}.Normalized()
	if got.LoadMode != UsenetLoadModeBalanced || !*got.FillMissingArticles {
		t.Fatalf("normalized = %+v", got)
	}
	if got.MaxMissingInARow != 20 || got.MaxMissingPerFile != 1 || got.MaxMissingPer100MB != def.MaxMissingPer100MB {
		t.Fatalf("limits = %d, %d, %d", got.MaxMissingInARow, got.MaxMissingPer100MB, got.MaxMissingPerFile)
	}
}

func TestUsenetPoolSettingsKeepOmitted(t *testing.T) {
	off := false
	saved := UsenetPoolSettings{LoadMode: UsenetLoadModeBalanced, FillMissingArticles: &off, MaxMissingInARow: 3, MaxMissingPer100MB: 4, MaxMissingPerFile: 5}
	if got := (UsenetPoolSettings{}).KeepOmitted(saved); got != saved {
		t.Fatalf("omitted values = %+v, want the saved ones", got)
	}
	sent := DefaultUsenetPoolSettings()
	if got := sent.KeepOmitted(saved); got != sent {
		t.Fatalf("sent values = %+v, want %+v", got, sent)
	}
}
