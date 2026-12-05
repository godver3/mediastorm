package prewarm

import (
	"context"
	"testing"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

// An entry restricted to the video a browser plays (Avoid Video
// Transcoding) is renewed for its client, under the same restricted scope.
func TestReResolveExpiredKeepsCopyVideoScope(t *testing.T) {
	const scope = "tv-scope|prefervideo:h264"
	store := playback.NewPrequeueStore(30 * time.Minute)
	entry, _ := store.CreateScoped("title1", "Movie", "user1", "movie", 2007, nil, "prewarm", scope)
	store.Update(entry.ID, func(e *playback.PrequeueEntry) {
		e.Status = playback.PrequeueStatusReady
		e.StreamPath = "/old"
		e.AudioTracks = []playback.AudioTrackInfo{{Index: 0, Language: "eng", Codec: "aac"}}
	})
	store.ForceExpiry(entry.ID, time.Now().Add(-time.Minute))

	svc := NewService(nil, "")
	svc.SetPrequeueStore(store)
	svc.SetClientsService(renewalClients{})
	svc.SetScopeKeyFunc(func(_, clientID, _ string) string {
		if clientID == "tv" {
			return "tv-scope"
		}
		return "profile-scope"
	})
	var gotClient, gotScope string
	svc.SetScopedWorkerFunc(func(ctx context.Context, title, name, imdb, media string, year int, user, client, scopeKey string, ep *models.EpisodeReference) (string, error) {
		gotClient, gotScope = client, scopeKey
		next, _ := store.CreateScoped(title, name, user, media, year, ep, "prewarm", scopeKey)
		store.Update(next.ID, func(e *playback.PrequeueEntry) {
			e.Status = playback.PrequeueStatusReady
			e.StreamPath = "/new"
		})
		return next.ID, nil
	})
	svc.entries[entryKey("title1", "user1", scope)] = &WarmEntry{TitleID: "title1", UserID: "user1", SettingsScopeKey: scope, PrequeueID: entry.ID, ExpiresAt: time.Now().Add(12 * time.Hour)}

	if n := svc.reResolveExpired(context.Background()); n != 1 {
		t.Fatalf("re-resolved %d, want 1", n)
	}
	if gotClient != "tv" || gotScope != scope {
		t.Fatalf("renewed for client %q scope %q, want tv %q", gotClient, gotScope, scope)
	}
}
