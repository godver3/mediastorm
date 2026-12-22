package handlers

import (
	"path/filepath"
	"testing"
	"time"

	"novastream/models"
	"novastream/services/badstreams"
)

func newTestStreamReleaseRegistry(t *testing.T) (*streamReleaseRegistry, *badstreams.Service) {
	t.Helper()
	service := badstreams.New(filepath.Join(t.TempDir(), "bad_streams.json"))
	return &streamReleaseRegistry{releases: make(map[string]streamRelease), badStreams: service}, service
}

func hocusPocusResult() models.NZBResult {
	return models.NZBResult{
		Title:       "Hocus.Pocus.1993.2160p.DSNP.WEB-DL.DDP.5.1.DV.HDR.H.265-PiRaTeS",
		ServiceType: models.ServiceTypeUsenet,
		Attributes:  map[string]string{"provider": "NZBGeek"},
	}
}

func TestStreamReleaseRegistryMarksReleaseBadOnMissingArticles(t *testing.T) {
	registry, service := newTestStreamReleaseRegistry(t)
	result := hocusPocusResult()
	registry.remember("/webdav/Hocus.pocus.1993.mkv", result)

	// The read path reports the path without the /webdav prefix.
	if !registry.markBad("/Hocus.pocus.1993.mkv", streamFailureRecord{Reason: "article_not_found"}) {
		t.Fatal("markBad returned false for a missing-article failure")
	}
	if !service.IsBad(result) {
		t.Fatal("release was not marked bad")
	}
}

// A filled hole marks the release damaged for later searches, but is neither bad, a
// failure of the stream nor a reason to migrate off it.
func TestReportFilledGapOnlyMarksTheRelease(t *testing.T) {
	registry, service := newTestStreamReleaseRegistry(t)
	previous := defaultStreamReleaseRegistry
	defaultStreamReleaseRegistry = registry
	t.Cleanup(func() { defaultStreamReleaseRegistry = previous })
	result := hocusPocusResult()
	registry.remember("/webdav/gaps/Hocus.pocus.1993.mkv", result)

	(&VideoHandler{}).ReportFilledGap("/gaps/Hocus.pocus.1993.mkv")
	deadline := time.Now().Add(5 * time.Second)
	for !service.IsDamaged(result) {
		if time.Now().After(deadline) {
			t.Fatal("release was not marked damaged")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if service.IsBad(result) {
		t.Fatal("a release that played was marked bad")
	}
	if reason := service.List()[0].Reason; reason != "playback:missing_articles_filled" {
		t.Fatalf("reason = %q", reason)
	}
	if reason, ok := ConfirmedStreamFailure("/webdav/gaps/Hocus.pocus.1993.mkv"); ok {
		t.Fatalf("filled gap counted as a stream failure: %s", reason)
	}
}

func TestStreamReleaseRegistryIgnoresTransientFailures(t *testing.T) {
	registry, service := newTestStreamReleaseRegistry(t)
	result := hocusPocusResult()
	registry.remember("/webdav/Hocus.pocus.1993.mkv", result)

	for _, reason := range []string{"provider_unavailable", "stream_not_found"} {
		if registry.markBad("/Hocus.pocus.1993.mkv", streamFailureRecord{Reason: reason}) {
			t.Fatalf("markBad marked a release bad for %s", reason)
		}
	}
	if service.IsBad(result) {
		t.Fatal("release was marked bad for a transient failure")
	}
}

func TestStreamReleaseRegistryIgnoresUnknownPaths(t *testing.T) {
	registry, service := newTestStreamReleaseRegistry(t)
	if registry.markBad("/other.mkv", streamFailureRecord{Reason: "article_not_found"}) {
		t.Fatal("markBad marked an unresolved path")
	}
	if len(service.List()) != 0 {
		t.Fatal("registry recorded an entry for an unresolved path")
	}
}
