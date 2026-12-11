package jellyfinbridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
)

// --- Sessions/Capabilities ----------------------------------------------

// clientCapabilities is what a client reports with Sessions/Capabilities
// (query) or Sessions/Capabilities/Full (Jellyfin's ClientCapabilitiesDto).
type clientCapabilities struct {
	PlayableMediaTypes   []string        `json:"PlayableMediaTypes"`
	SupportedCommands    []string        `json:"SupportedCommands"`
	SupportsMediaControl bool            `json:"SupportsMediaControl"`
	DeviceProfile        json.RawMessage `json:"DeviceProfile"`
	updated              time.Time
}

// capabilityStore keeps the last capabilities per profile and device, in
// memory (clients report them again on every connect; a new login on the
// device replaces them, a logout drops them). The zero value is ready.
type capabilityStore struct {
	mu       sync.Mutex
	byDevice map[string]*clientCapabilities
}

const (
	maxStoredCapabilities = 500
	// maxStoredDeviceProfile bounds a stored DeviceProfile (real ones are a
	// few KiB); a larger one is not kept.
	maxStoredDeviceProfile = 64 << 10
)

// capabilityKey is the caller's entry: its profile and device (its token
// for a client without a device ID).
func capabilityKey(p *principal) string {
	if p.Client.DeviceID == "" {
		return "token|" + p.Session.Token
	}
	return p.Profile.ID + "|" + p.Client.DeviceID
}

func (c *capabilityStore) put(key string, caps *clientCapabilities) {
	if key == "" {
		return
	}
	if len(caps.DeviceProfile) > maxStoredDeviceProfile {
		caps.DeviceProfile = nil
	}
	caps.updated = time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byDevice == nil {
		c.byDevice = map[string]*clientCapabilities{}
	}
	if _, ok := c.byDevice[key]; !ok && len(c.byDevice) >= maxStoredCapabilities {
		oldest := ""
		for k, v := range c.byDevice {
			if oldest == "" || v.updated.Before(c.byDevice[oldest].updated) {
				oldest = k
			}
		}
		delete(c.byDevice, oldest)
	}
	c.byDevice[key] = caps
}

func (c *capabilityStore) get(key string) *clientCapabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byDevice[key]
}

// drop forgets the entry (logout).
func (c *capabilityStore) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byDevice, key)
}

// deviceProfile is the DeviceProfile the client reported (nil if none):
// PlaybackInfo falls back to it when the request carries none.
func (c *capabilityStore) deviceProfile(key string) json.RawMessage {
	if caps := c.get(key); caps != nil {
		return caps.DeviceProfile
	}
	return nil
}

// apply puts the reported capabilities into the caller's session info.
func (c *capabilityStore) apply(key string, info *dto.SessionInfoDto) {
	caps := c.get(key)
	if caps == nil {
		return
	}
	if caps.PlayableMediaTypes != nil {
		info.PlayableMediaTypes = caps.PlayableMediaTypes
	}
	if caps.SupportedCommands != nil {
		info.SupportedCommands = caps.SupportedCommands
	}
	info.SupportsMediaControl = caps.SupportsMediaControl
}

// handleCapabilities stores what the client reports; full reads the body
// (Capabilities/Full), otherwise the query.
func (s *Server) handleCapabilities(full bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principalFrom(r)
		caps := &clientCapabilities{}
		if full {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(caps); err != nil {
				writeError(w, http.StatusBadRequest, "Invalid capabilities")
				return
			}
			if len(caps.DeviceProfile) > 0 && string(caps.DeviceProfile) == "null" {
				caps.DeviceProfile = nil
			}
		} else {
			caps.PlayableMediaTypes = queryList(r, "PlayableMediaTypes")
			caps.SupportedCommands = queryList(r, "SupportedCommands")
			caps.SupportsMediaControl, _ = strconv.ParseBool(queryValue(r, "SupportsMediaControl"))
		}
		s.capabilities.put(capabilityKey(p), caps)
		w.WriteHeader(http.StatusNoContent)
	}
}

// --- legacy /PlayingItems reports ----------------------------------------

// handleLegacyPlaying serves the old playback report routes
// (POST /PlayingItems/{id}, POST .../Progress, DELETE /PlayingItems/{id},
// also under /Users/{uid}), which carry everything in the path and query:
// they are turned into the body the modern report routes take.
func (s *Server) handleLegacyPlaying(kind string) http.HandlerFunc {
	report := s.handlePlaybackReport(kind)
	return func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"ItemId": pathVar(r, "itemid")}
		for _, name := range []string{"MediaSourceId", "PlaySessionId", "PlayMethod", "LiveStreamId"} {
			if v := queryValue(r, name); v != "" {
				body[name] = v
			}
		}
		for _, name := range []string{"PositionTicks", "AudioStreamIndex", "SubtitleStreamIndex"} {
			if n, err := strconv.ParseInt(queryValue(r, name), 10, 64); err == nil {
				body[name] = n
			}
		}
		for _, name := range []string{"IsPaused", "IsMuted", "CanSeek"} {
			if b, err := strconv.ParseBool(queryValue(r, name)); err == nil {
				body[name] = b
			}
		}
		raw, _ := json.Marshal(body)
		r2 := r.Clone(r.Context())
		r2.Body = io.NopCloser(bytes.NewReader(raw))
		r2.ContentLength = int64(len(raw))
		r2.Header.Set("Content-Type", "application/json")
		report(w, r2)
	}
}

// --- informational PlaybackInfo -------------------------------------------

// informationalPlaybackInfo answers a PlaybackInfo that only asks what
// would play (playbackInfoRequest.informational) for a movie or episode
// with what is known: the play session already handed out to the device,
// or else a source whose stream is resolved only when it is opened (the
// master playlist and the stream URL open a play session then). Nothing is
// searched, prequeued or switched, and a stop from Active Streams stays in
// force. It reports false for other items, which take the normal path.
func (s *Server) informationalPlaybackInfo(w http.ResponseWriter, r *http.Request, p *principal, itemID string, req playbackInfoRequest) bool {
	ref, ok := s.ids.get(itemID)
	if !ok || (ref.Kind != refMovie && ref.Kind != refEpisode) || !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
		return false
	}
	if sess, ok := s.plays.latestForItem(p.Profile.ID, itemID, p.Client.DeviceID, ""); ok && !sess.Live &&
		(req.MediaSourceID == "" || strings.EqualFold(req.MediaSourceID, itemID) || strings.EqualFold(req.MediaSourceID, sess.MediaSourceID)) {
		sess.mu.Lock()
		status := sess.status
		sess.mu.Unlock()
		if status == nil || status.Status != playback.PrequeueStatusFailed {
			// Describing the session's source changes nothing it learned:
			// no new defaults, caps or profile.
			req.readOnly = true
			source := s.vodMediaSource(r, p, sess, status, req)
			if strings.EqualFold(strings.TrimSpace(req.MediaSourceID), itemID) {
				source.ID = itemID
			}
			writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{source}, PlaySessionID: sess.ID})
			return true
		}
	}

	sourceID := strings.TrimSpace(req.MediaSourceID)
	if sourceID == "" || strings.EqualFold(sourceID, itemID) {
		sourceID = s.mediaSourceID(p.Profile.ID, p.Client.DeviceID, itemID)
	}
	q := url.Values{}
	q.Set("MediaSourceId", sourceID)
	q.Set("ApiKey", p.Session.Token)
	if p.Client.DeviceID != "" {
		q.Set("DeviceId", p.Client.DeviceID)
	}
	hlsOptions{
		noVideoCopy: req.AllowVideoCopy != nil && !*req.AllowVideoCopy,
		noAudioCopy: req.AllowAudioCopy != nil && !*req.AllowAudioCopy,
		maxBitrate:  req.bitrateLimit(parseClientProfile(req.DeviceProfile)),
	}.encode(q)
	id := itemID
	if req.MediaSourceID != "" {
		id = req.MediaSourceID
	}
	source := versionStub(id, "mediastorm", nil)
	source.ETag = sourceID
	if req.EnableTranscoding == nil || *req.EnableTranscoding {
		source.TranscodingURL = fmt.Sprintf("/videos/%s/master.m3u8?%s", itemID, q.Encode())
		source.TranscodingSubProtocol = "hls"
		source.TranscodingContainer = "ts"
	} else {
		source.SupportsTranscoding = false
	}
	writeJSON(w, http.StatusOK, dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{source}})
	return true
}
