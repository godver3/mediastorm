package handlers

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"novastream/internal/auth"
	"novastream/models"
)

func enrichPlaybackUpdateFromStream(update models.PlaybackProgressUpdate, meta StreamMediaMetadata) models.PlaybackProgressUpdate {
	if update.MediaType == "" {
		update.MediaType = meta.MediaType
	}
	if update.ItemID == "" {
		update.ItemID = meta.ItemID
	}
	if update.MovieName == "" {
		update.MovieName = firstStreamValue(meta.MovieName, meta.Title)
	}
	if update.SeriesName == "" {
		update.SeriesName = firstStreamValue(meta.SeriesName, meta.Title)
	}
	if update.EpisodeName == "" {
		update.EpisodeName = meta.EpisodeName
	}
	if update.SeriesID == "" {
		update.SeriesID = meta.SeriesID
	}
	if update.SeasonNumber == 0 {
		update.SeasonNumber = meta.SeasonNumber
	}
	if update.EpisodeNumber == 0 {
		update.EpisodeNumber = meta.EpisodeNumber
	}
	if update.Year == 0 {
		update.Year = meta.Year
	}
	if update.PosterURL == "" {
		update.PosterURL = meta.PosterURL
	}
	if update.NotificationImageURL == "" {
		update.NotificationImageURL = meta.NotificationImageURL
	}
	if len(update.ExternalIDs) == 0 && len(meta.ExternalIDs) > 0 {
		update.ExternalIDs = meta.ExternalIDs
	}
	return update
}

func firstStreamValue(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// StartStream registers a new stream and returns its ID, a bytes counter, and an activity timestamp counter.
// The caller should atomically update the bytes counter with total bytes transferred
// and the activity counter with time.Now().UnixNano() on each write.
func (t *StreamTracker) StartStream(r *http.Request, path string, contentLength int64, rangeStart, rangeEnd int64) (string, *int64, *int64) {
	return t.StartStreamWithAccount(r, path, contentLength, rangeStart, rangeEnd, "")
}

// StartStreamWithAccount is like StartStream but also records the account ID.
func (t *StreamTracker) StartStreamWithAccount(r *http.Request, path string, contentLength int64, rangeStart, rangeEnd int64, accountID string) (string, *int64, *int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneStopSignalsLocked()
	t.pruneRecentlyEndedLocked(time.Now())

	id := generateStreamID(atomic.AddUint64(&t.counter, 1))

	// Get client IP
	clientIP := getClientIP(r)

	// Extract filename
	filename := filepath.Base(path)

	// Extract profile info from query params
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		profileID = r.URL.Query().Get("userId")
	}
	profileName := r.URL.Query().Get("profileName")

	now := time.Now()
	bytesCounter := new(int64)
	activityCounter := new(int64)
	*activityCounter = now.UnixNano()

	stream := &TrackedStream{
		ID:              id,
		Path:            path,
		Filename:        filename,
		ClientIP:        clientIP,
		ClientID:        requestClientID(r),
		ProfileID:       profileID,
		ProfileName:     profileName,
		AccountID:       accountID,
		StartTime:       now,
		LastActivity:    now,
		ContentLength:   contentLength,
		RangeStart:      rangeStart,
		RangeEnd:        rangeEnd,
		Method:          r.Method,
		UserAgent:       r.UserAgent(),
		ViaShareLink:    auth.IsShareLinkRequest(r),
		MediaMetadata:   parseStreamMediaMetadata(r),
		bytesCounter:    bytesCounter,
		activityCounter: activityCounter,
	}

	t.streams[id] = stream
	return id, bytesCounter, activityCounter
}

// MarkStreamLive tags a tracked stream as a Live TV relay.
func (t *StreamTracker) MarkStreamLive(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if stream, ok := t.streams[id]; ok {
		stream.IsLive = true
	}
}

// SetStreamClientPath records the source path the player uses for a tracked
// stream whose tracked Path is a rewritten form of it.
func (t *StreamTracker) SetStreamClientPath(id, clientPath string) {
	clientPath = strings.TrimSpace(clientPath)
	if clientPath == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if stream, ok := t.streams[id]; ok {
		stream.clientPath = clientPath
	}
}

// matchesSourcePath reports whether a player-reported (or normalized) source
// path names this stream, under either its tracked or its client path.
func (stream *TrackedStream) matchesSourcePath(path string) bool {
	normalized := normalizeStreamFailurePath(path)
	if normalized == "" {
		return false
	}
	if normalizeStreamFailurePath(stream.Path) == normalized {
		return true
	}
	return stream.clientPath != "" && normalizeStreamFailurePath(stream.clientPath) == normalized
}

// SetStreamCancel attaches a cancellation function to a tracked stream.
func (t *StreamTracker) SetStreamCancel(id string, cancel context.CancelFunc) bool {
	if cancel == nil {
		return false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	stream, ok := t.streams[id]
	if !ok {
		return false
	}
	stream.cancel = cancel
	return true
}

func (t *StreamTracker) pruneStopSignalsLocked() {
	if t.stopPlaybacks == nil {
		t.stopPlaybacks = make(map[string]time.Time)
	}
	if t.blockedPlaybacks == nil {
		t.blockedPlaybacks = make(map[string]time.Time)
	}
	now := time.Now()
	for key, expiresAt := range t.stopPlaybacks {
		if !expiresAt.After(now) {
			delete(t.stopPlaybacks, key)
		}
	}
	for key, expiresAt := range t.blockedPlaybacks {
		if !expiresAt.After(now) {
			delete(t.blockedPlaybacks, key)
		}
	}
}

// markStopKeysLocked raises the one-shot heartbeat stop and the stream block for keys.
func (t *StreamTracker) markStopKeysLocked(keys []string) {
	now := time.Now()
	for _, key := range keys {
		t.stopPlaybacks[key] = now.Add(playbackStopSignalDuration)
		t.blockedPlaybacks[key] = now.Add(playbackStreamBlockDuration)
	}
}

// PlaybackBlocked reports whether a stream request belongs to a playback that
// was stopped from the dashboard within the block window. It does not consume
// the heartbeat signal.
func (t *StreamTracker) PlaybackBlocked(r *http.Request) bool {
	q := r.URL.Query()
	meta := parseStreamMediaMetadata(r)
	profileID := q.Get("profileId")
	if profileID == "" {
		profileID = q.Get("userId")
	}
	profileName := q.Get("profileName")
	keys := liveControlKeys(profileID, profileName, meta)
	if meta.ItemID != "" {
		for _, userID := range []string{profileID, profileName} {
			if strings.TrimSpace(userID) != "" {
				keys = append(keys, playbackControlKey(userID, meta.MediaType, meta.ItemID))
			}
		}
	}
	if len(keys) == 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneStopSignalsLocked()
	for _, key := range keys {
		if _, ok := t.blockedPlaybacks[key]; ok {
			return true
		}
	}
	return false
}

func (t *StreamTracker) pruneMigrationSignalsLocked() {
	if t.migrationSignals == nil {
		t.migrationSignals = make(map[string]playbackMigrationSignal)
	}
	now := time.Now()
	for key, signal := range t.migrationSignals {
		if !signal.expiresAt.After(now) {
			delete(t.migrationSignals, key)
		}
	}
}

func playbackControlKey(userID, mediaType, itemID string) string {
	return strings.ToLower(strings.TrimSpace(userID)) + "|" +
		strings.ToLower(strings.TrimSpace(mediaType)) + "|" +
		strings.ToLower(strings.TrimSpace(itemID))
}

func playbackMigrationKey(controlKey, sourcePath string) string {
	normalizedPath := normalizeStreamFailurePath(sourcePath)
	if normalizedPath == "" {
		return controlKey
	}
	return controlKey + "\x00" + normalizedPath
}

func (t *StreamTracker) playbackMigrationSignalLocked(controlKey, sourcePath string) (string, playbackMigrationSignal, bool) {
	if normalizedPath := normalizeStreamFailurePath(sourcePath); normalizedPath != "" {
		key := playbackMigrationKey(controlKey, normalizedPath)
		signal, ok := t.migrationSignals[key]
		return key, signal, ok
	}

	// Backward compatibility for clients that do not yet report sourcePath:
	// return the freshest recommendation associated with this playback item.
	prefix := controlKey + "\x00"
	bestKey := ""
	bestSignal := playbackMigrationSignal{}
	for key, signal := range t.migrationSignals {
		if key != controlKey && !strings.HasPrefix(key, prefix) {
			continue
		}
		if bestKey == "" || playbackMigrationSignalPriority(signal.reason) > playbackMigrationSignalPriority(bestSignal.reason) ||
			(playbackMigrationSignalPriority(signal.reason) == playbackMigrationSignalPriority(bestSignal.reason) && signal.expiresAt.After(bestSignal.expiresAt)) {
			bestKey = key
			bestSignal = signal
		}
	}
	return bestKey, bestSignal, bestKey != ""
}

func (t *StreamTracker) recordPlaybackMigrationSignalLocked(key string, signal playbackMigrationSignal) {
	existing, ok := t.migrationSignals[key]
	if ok && existing.expiresAt.After(time.Now()) &&
		playbackMigrationSignalPriority(existing.reason) > playbackMigrationSignalPriority(signal.reason) {
		return
	}
	t.migrationSignals[key] = signal
}

func streamPlaybackControlKeys(stream *TrackedStream) []string {
	if stream == nil {
		return nil
	}
	live := liveControlKeys(stream.ProfileID, stream.ProfileName, stream.MediaMetadata)
	if strings.TrimSpace(stream.MediaMetadata.ItemID) == "" {
		return live
	}

	seen := make(map[string]bool)
	var keys []string
	add := func(userID string) {
		if strings.TrimSpace(userID) == "" {
			return
		}
		key := playbackControlKey(userID, stream.MediaMetadata.MediaType, stream.MediaMetadata.ItemID)
		if seen[key] {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}

	add(stream.ProfileID)
	add(stream.ProfileName)
	return append(keys, live...)
}

// liveControlKeys identifies a live channel's playback by profile and channel URL:
// live channels often have no item ID, and the URL rides on every live request
// (the tune, its direct stream, the HLS session's metadata).
func liveControlKeys(profileID, profileName string, meta StreamMediaMetadata) []string {
	if meta.MediaType != "channel" && meta.MediaType != "live" {
		return nil
	}
	channelURL := strings.TrimSpace(meta.LiveSourceURL)
	if channelURL == "" {
		return nil
	}
	var keys []string
	for _, userID := range []string{profileID, profileName} {
		if strings.TrimSpace(userID) != "" {
			keys = append(keys, playbackControlKey(userID, "live", channelURL))
		}
	}
	return keys
}

// MarkStopLivePlayback blocks a live channel's playback for the profile: its
// tune and stream requests are refused for the block window, so a player's
// automatic retune can't bring it back.
func (t *StreamTracker) MarkStopLivePlayback(profileID, profileName string, meta StreamMediaMetadata) bool {
	keys := liveControlKeys(profileID, profileName, meta)
	if len(keys) == 0 {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneStopSignalsLocked()
	t.markStopKeysLocked(keys)
	return true
}

func trackedStreamSlotKey(stream *TrackedStream) string {
	if stream == nil {
		return ""
	}
	return streamSlotKey(stream.ProfileID, stream.ProfileName, stream.ClientIP, stream.MediaMetadata.MediaType, stream.MediaMetadata.ItemID, stream.Path)
}

func requestStreamSlotKey(r *http.Request, path string) string {
	profileID := r.URL.Query().Get("profileId")
	if profileID == "" {
		profileID = r.URL.Query().Get("userId")
	}
	metadata := parseStreamMediaMetadata(r)
	return streamSlotKey(profileID, r.URL.Query().Get("profileName"), getClientIP(r), metadata.MediaType, metadata.ItemID, path)
}

func streamSlotKey(profileID, profileName, clientIP, mediaType, itemID, path string) string {
	profile := strings.ToLower(strings.TrimSpace(profileID))
	if profile == "" {
		profile = strings.ToLower(strings.TrimSpace(profileName))
	}
	if profile == "" {
		profile = "ip:" + strings.ToLower(strings.TrimSpace(clientIP))
	}

	mediaKey := strings.ToLower(strings.TrimSpace(itemID))
	if mediaKey != "" {
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
		if mediaType != "" {
			mediaKey = mediaType + ":" + mediaKey
		}
	} else {
		mediaKey = "path:" + strings.ToLower(strings.TrimSpace(path))
	}

	return profile + "|" + mediaKey
}

// MarkStopPlaybackForProfileMedia marks a profile/media pair as disallowed on heartbeat.
func (t *StreamTracker) MarkStopPlaybackForProfileMedia(profileID, profileName, mediaType, itemID string) bool {
	if strings.TrimSpace(itemID) == "" {
		return false
	}

	seen := make(map[string]bool)
	var keys []string
	add := func(userID string) {
		if strings.TrimSpace(userID) == "" {
			return
		}
		key := playbackControlKey(userID, mediaType, itemID)
		if seen[key] {
			return
		}
		seen[key] = true
		keys = append(keys, key)
	}
	add(profileID)
	add(profileName)
	if len(keys) == 0 {
		return false
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneStopSignalsLocked()

	t.markStopKeysLocked(keys)
	return true
}

// MarkStopPlayback marks the playback tied to a tracked stream as disallowed on heartbeat.
// A stream whose request just ended (a native player between two range
// requests, still listed on the dashboard) can be stopped too; it then no
// longer lingers.
func (t *StreamTracker) MarkStopPlayback(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneStopSignalsLocked()

	stream, ok := t.streams[id]
	ended, lingering := t.recentlyEnded[id]
	if !ok && lingering {
		stream, ok = ended.stream, ended.stream != nil
	}
	if !ok {
		return false
	}

	keys := streamPlaybackControlKeys(stream)
	if len(keys) == 0 {
		return false
	}
	t.markStopKeysLocked(keys)
	if lingering {
		t.terminateEndedSlotLocked(ended.stream)
	}
	return true
}
