package liveusage

import (
	"strings"
	"sync"
	"time"
)

type ActiveRecording struct {
	ID        string
	ProfileID string
	// ChannelID and SourceURL tell which Live TV source the recording reads
	// from, so it takes a slot in that source's provider bucket.
	ChannelID string
	SourceURL string
	StartedAt time.Time
}

type Tracker struct {
	mu         sync.RWMutex
	recordings map[string]ActiveRecording
}

var globalTracker = &Tracker{
	recordings: make(map[string]ActiveRecording),
}

func GetTracker() *Tracker {
	return globalTracker
}

func (t *Tracker) StartRecording(id, profileID string) {
	t.StartRecordingFrom(id, profileID, "", "")
}

// StartRecordingFrom records an active recording with the channel and stream
// URL it reads, used to find its provider bucket.
func (t *Tracker) StartRecordingFrom(id, profileID, channelID, sourceURL string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.recordings[id] = ActiveRecording{
		ID:        id,
		ProfileID: strings.TrimSpace(profileID),
		ChannelID: strings.TrimSpace(channelID),
		SourceURL: strings.TrimSpace(sourceURL),
		StartedAt: time.Now(),
	}
}

func (t *Tracker) EndRecording(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.recordings, id)
}

func (t *Tracker) ListRecordings() []ActiveRecording {
	t.mu.RLock()
	defer t.mu.RUnlock()

	recordings := make([]ActiveRecording, 0, len(t.recordings))
	for _, recording := range t.recordings {
		recordings = append(recordings, recording)
	}
	return recordings
}
