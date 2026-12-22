package badstreams

import (
	"path/filepath"
	"testing"

	"novastream/models"
)

func TestDamagedReleaseStaysAvailableBehindTheOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad_streams.json")
	svc := New(path)
	mark := func(title, reason string) {
		t.Helper()
		if _, err := svc.Mark(MarkRequest{ReleaseName: title, ServiceType: "usenet", Reason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	result := func(title string) models.NZBResult {
		return models.NZBResult{Title: title, ServiceType: models.ServiceTypeUsenet}
	}
	mark("Damaged", ReasonFilledGaps)
	mark("Bad", "playback:article_not_found")

	svc = New(path) // the marks as they are read back
	got := svc.FilterResults([]models.NZBResult{result("Damaged"), result("Bad"), result("Good")})
	if len(got) != 2 || got[0].Title != "Good" || got[1].Title != "Damaged" {
		t.Fatalf("results = %+v, want Good, then Damaged", got)
	}
	if svc.Match(result("Damaged")) != nil {
		t.Fatal("a damaged release is refused on playback")
	}

	// Playing past a hole does not lift a bad mark, and any other mark replaces the damage.
	mark("Bad", ReasonFilledGaps)
	if !svc.IsBad(result("Bad")) || svc.IsDamaged(result("Bad")) {
		t.Fatal("a bad release became merely damaged")
	}
	mark("Damaged", "") // by hand, without a reason
	if !svc.IsBad(result("Damaged")) || svc.IsDamaged(result("Damaged")) {
		t.Fatal("marking a damaged release bad had no effect")
	}
}
