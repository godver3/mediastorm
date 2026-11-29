package indexer

import (
	"testing"
	"time"

	"novastream/models"
)

func TestCacheSearchOutcome(t *testing.T) {
	s := &Service{}
	results := []models.NZBResult{{Title: "Bluey.Minisodes.S01E02"}}

	s.cacheSearchOutcome("complete", "q", results, true)
	if _, ok := s.getCachedSearchResults("complete", time.Now().Add(searchResultsCacheTTL-time.Second)); !ok {
		t.Fatal("complete search should be cached for the full TTL")
	}

	s.cacheSearchOutcome("partial", "q", results, false)
	if _, ok := s.getCachedSearchResults("partial", time.Now().Add(time.Minute)); !ok {
		t.Fatal("partial search should be shared for a short while")
	}
	if _, ok := s.getCachedSearchResults("partial", time.Now().Add(partialSearchCacheTTL+time.Second)); ok {
		t.Fatal("partial search should expire after partialSearchCacheTTL")
	}

	s.cacheSearchOutcome("empty", "q", nil, false)
	if _, ok := s.getCachedSearchResults("empty", time.Now()); ok {
		t.Fatal("a failed search with no results must not be cached")
	}
}
