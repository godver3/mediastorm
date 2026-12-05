package handlers

import (
	"strings"
	"time"
)

// hlsVODSlotIdleTimeout is how long a VOD HLS session keeps its stream slot
// after its last segment request or keepalive (players keep paused sessions
// alive with keepalives).
const hlsVODSlotIdleTimeout = 30 * time.Second

// hlsVODPlaybackSlots lists the VOD HLS sessions in use as stream-limit slots.
// The StreamTracker never sees their transport, so without this they were
// neither counted nor limited.
func (h *VideoHandler) hlsVODPlaybackSlots() []ExternalPlaybackSlot {
	if h == nil || h.hlsManager == nil {
		return nil
	}
	now := time.Now()
	type sessionSlot struct{ key, profileID string }
	var pending []sessionSlot
	h.hlsManager.mu.RLock()
	for _, session := range h.hlsManager.sessions {
		session.mu.RLock()
		activity := session.LastSegmentRequest
		if session.LastAccess.After(activity) {
			activity = session.LastAccess
		}
		if !session.IsLive && now.Sub(activity) <= hlsVODSlotIdleTimeout {
			path := session.OriginalPath
			if path == "" {
				path = session.Path
			}
			pending = append(pending, sessionSlot{
				key: streamSlotKey(session.ProfileID, session.ProfileName, session.ClientIP,
					session.MediaMetadata.MediaType, session.MediaMetadata.ItemID, hlsSlotPath(path)),
				profileID: strings.TrimSpace(session.ProfileID),
			})
		}
		session.mu.RUnlock()
	}
	h.hlsManager.mu.RUnlock()

	slots := make([]ExternalPlaybackSlot, 0, len(pending))
	for _, p := range pending {
		accountID := ""
		if h.usersSvc != nil && p.profileID != "" {
			if user, ok := h.usersSvc.Get(p.profileID); ok {
				accountID = user.AccountID
			}
		}
		slots = append(slots, ExternalPlaybackSlot{SlotKey: p.key, ProfileID: p.profileID, AccountID: accountID})
	}
	return slots
}

// hlsSlotPath matches the cleaned path StartHLSSession checks the limit with.
func hlsSlotPath(path string) string {
	if strings.HasPrefix(path, "/webdav/") {
		return strings.TrimPrefix(path, "/webdav")
	}
	if strings.HasPrefix(path, "webdav/") {
		return "/" + strings.TrimPrefix(path, "webdav/")
	}
	return path
}

// RegisterHLSStreamSlots makes VOD HLS sessions count toward the VOD stream limits.
func (h *VideoHandler) RegisterHLSStreamSlots() {
	if h == nil {
		return
	}
	GetStreamTracker().SetExternalSlotSource(h.hlsVODPlaybackSlots)
}
