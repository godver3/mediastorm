package handlers

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"novastream/models"
	"novastream/services/badstreams"
	"novastream/services/indexer"
	"novastream/services/playback"
)

func damagedReleases(t *testing.T, titles ...string) *badstreams.Service {
	t.Helper()
	svc := badstreams.New(filepath.Join(t.TempDir(), "bad_streams.json"))
	for _, title := range titles {
		if _, err := svc.Mark(badstreams.MarkRequest{ReleaseName: title, Reason: "playback:" + filledGapFailureReason}); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func TestDemoteDamagedResultsKeepsFilteredPlaces(t *testing.T) {
	results := splitSearchResult("usenet", models.ServiceTypeUsenet, 4).Scored
	results[1].FilterStatus = "filtered"
	if n := demoteDamagedResults(results, damagedReleases(t, "usenet-0", "usenet-1")); n != 1 {
		t.Fatalf("damaged = %d, want 1", n)
	}
	var got []string
	for _, result := range results {
		got = append(got, result.Title)
	}
	if want := []string{"usenet-2", "usenet-1", "usenet-3", "usenet-0"}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// The feeder offers damaged releases after every other one of both sources, and offers
// them at all when they are the only ones.
func TestPrequeueSearchFeederOffersDamagedReleasesLast(t *testing.T) {
	for _, tc := range []struct {
		name           string
		usenet, debrid int
		want           []string
	}{
		{"others from both sources", 2, 2, []string{"debrid-0", "debrid-1", "usenet-1", "usenet-0"}},
		{"others from one source", 1, 2, []string{"debrid-0", "debrid-1", "usenet-0"}},
		{"the only release", 1, 0, []string{"usenet-0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, state := newStreamCandidateSource(), newPrequeueFeedState()
			usenetCh := make(chan indexer.ScoredSplitSearchResult, 1)
			debridCh := make(chan indexer.ScoredSplitSearchResult, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := &PrequeueHandler{store: playback.NewPrequeueStore(time.Minute), badStreamsSvc: damagedReleases(t, "usenet-0")}
			go h.prequeueSearchFeeder(ctx, src, usenetCh, debridCh, state, prequeueFeederConfig{maxCandidates: 6})
			usenetCh <- splitSearchResult("usenet", models.ServiceTypeUsenet, tc.usenet)
			// The damaged release is ready first, and must wait for the slower source.
			time.Sleep(20 * time.Millisecond)
			debridCh <- splitSearchResult("debrid", models.ServiceTypeDebrid, tc.debrid)

			var got []string
			for {
				idx, candidate, ok := nextStreamCandidate(t, src)
				if !ok {
					break
				}
				got = append(got, candidate.Title)
				if damaged := src.bucket(idx) >= damagedCandidateBucket; damaged != (candidate.Title == "usenet-0") {
					t.Errorf("%s: bucket %d", candidate.Title, src.bucket(idx))
				}
			}
			if got[len(got)-1] != "usenet-0" {
				t.Errorf("order = %v, want the damaged release last", got)
			}
			slices.Sort(got)
			slices.Sort(tc.want)
			if !slices.Equal(got, tc.want) {
				t.Errorf("offered %v, want %v", got, tc.want)
			}
		})
	}
}
