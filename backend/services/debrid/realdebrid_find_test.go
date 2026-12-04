package debrid

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRealDebridFindTorrentIDByHashOnlyMatchesRecentAdds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/torrents" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`[
			{"id":"NEW","hash":"abc","added":"2026-12-04T17:21:41.000Z"},
			{"id":"OLD","hash":"abc","added":"2026-11-01T10:00:00.000Z"},
			{"id":"OTHER","hash":"def","added":"2026-12-04T17:21:41.000Z"}
		]`))
	}))
	defer srv.Close()

	c := NewRealDebridClient("key")
	c.baseURL = srv.URL
	cutoff := time.Date(2026, 12, 4, 17, 21, 30, 0, time.UTC)

	if id, err := c.FindTorrentIDByHash(context.Background(), "ABC", cutoff); err != nil || id != "NEW" {
		t.Fatalf("got %q, %v; want NEW", id, err)
	}
	// The user's own older copy is never a match.
	if id, _ := c.FindTorrentIDByHash(context.Background(), "abc", cutoff.Add(time.Hour)); id != "" {
		t.Fatalf("matched torrent added before the cutoff: %q", id)
	}
}
