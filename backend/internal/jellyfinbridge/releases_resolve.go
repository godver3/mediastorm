package jellyfinbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/models"
	"novastream/services/playback"
)

// resolveReleaseStatus resolves a release and describes it like a ready
// prequeue; the probe is cached on sess.
// A trial is an automatic try that mediastorm must not remember as the
// viewer's pick for Prefer Same Release.
func (s *Server) resolveReleaseStatus(ctx context.Context, p *principal, sess *playSession, r release, titleID string, trial bool) (*playback.PrequeueStatusResponse, error) {
	body, _ := json.Marshal(map[string]any{
		"result": r.Result, "profileId": p.Profile.ID, "includeTrackSelection": true,
		"titleId": titleID, "clientId": "jellyfin-" + p.Client.DeviceID, "releaseTrial": trial,
	})
	var res models.PlaybackResolution
	if _, err := callJSON(s.deps.Handlers.PlaybackResolve, internalRequest(ctx, p, http.MethodPost, "/api/playback/resolve", body, nil), &res); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(releaseQueueWait)
	for strings.TrimSpace(res.WebDAVPath) == "" && res.QueueID > 0 && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(1500 * time.Millisecond):
		}
		id := strconv.FormatInt(res.QueueID, 10)
		q := url.Values{"includeTrackSelection": {"true"}, "profileId": {p.Profile.ID}, "titleId": {titleID}}
		var next models.PlaybackResolution
		if _, err := callJSON(s.deps.Handlers.PlaybackQueue, internalRequest(ctx, p, http.MethodGet, "/api/playback/queue/"+id+"?"+q.Encode(), nil, map[string]string{"queueID": id}), &next); err != nil {
			return nil, err
		}
		res = next
	}
	if strings.TrimSpace(res.WebDAVPath) == "" {
		return nil, fmt.Errorf("release did not become playable")
	}

	var result models.NZBResult
	_ = json.Unmarshal(r.Result, &result)
	status := &playback.PrequeueStatusResponse{
		Status: playback.PrequeueStatusReady, StreamPath: res.WebDAVPath, DisplayName: result.Title,
		FileSize: res.FileSize, ServiceType: string(result.ServiceType),
		SelectedAudioTrack: res.TrackSelection.AudioStreamIndex(), SelectedSubtitleTrack: -1,
		TrackSelection: res.TrackSelection,
	}
	if status.FileSize <= 0 {
		status.FileSize = result.EffectiveItemSizeBytes()
	}
	if probe := s.probeMedia(ctx, p, sess, status); probe != nil {
		probe.fillStatus(status)
	}
	if sub := res.TrackSelection.SubtitleStreamIndex(); sub >= 0 {
		status.SelectedSubtitleTrack = sub
	}
	return status, nil
}

// prefetchNextEpisode searches the releases of the episode after itemID
// while itemID plays, so its versions are there when the client moves on.
func (s *Server) prefetchNextEpisode(p *principal, itemID string) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseSearchWait)
	defer cancel()
	item, ok := s.itemByID(ctx, p, nil, itemID, false)
	if !ok || item.SeriesID == "" {
		return
	}
	series, ok := s.ids.get(item.SeriesID)
	if !ok || series.Kind != refSeries {
		return
	}
	episodes := s.seriesEpisodes(ctx, s.newUserState(p.Profile.ID), s.seriesRefFrom(titleFromRef(series)), -1)
	for i, ep := range episodes {
		if ep.ID == itemID && i+1 < len(episodes) {
			s.prefetchReleases(p, episodes[i+1].ID)
			// Resolve and probe it too: it starts sooner, and its measured
			// length is the runtime clients see when they move on to it.
			s.prewarm(p, episodes[i+1].ID)
			return
		}
	}
}

// ttl is how long a finished search stays valid.
func (l *releaseList) ttl() time.Duration {
	if l.err != nil || len(l.items) == 0 {
		return releaseRetryTTL
	}
	return releaseListTTL
}

// findReleasesLabel names the version that searches for releases. Clients
// keep the version list they loaded with the item, so the releases show up
// when the item is opened again.
const findReleasesLabel = "Find releases (reopen to choose)"

// findReleasesID is the media source ID of an item's "Find releases…"
// version for one profile and device.
func (s *Server) findReleasesID(p *principal, itemID string) string {
	return s.mediaSourceID(p.Profile.ID, p.Client.DeviceID, itemID+"|find-releases")
}
