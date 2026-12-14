package dto

import (
	"time"
)

// LiveTvInfo is GET /LiveTv/Info.
type LiveTvInfo struct {
	Services     []any    `json:"Services"`
	IsEnabled    bool     `json:"IsEnabled"`
	EnabledUsers []string `json:"EnabledUsers"`
}

// GuideInfo is GET /LiveTv/GuideInfo.
type GuideInfo struct {
	StartDate time.Time `json:"StartDate"`
	EndDate   time.Time `json:"EndDate"`
}

// SessionInfoDto is a minimal entry of GET /Sessions.
type SessionInfoDto struct {
	ID                       string    `json:"Id"`
	UserID                   string    `json:"UserId"`
	UserName                 string    `json:"UserName,omitempty"`
	Client                   string    `json:"Client,omitempty"`
	DeviceID                 string    `json:"DeviceId,omitempty"`
	DeviceName               string    `json:"DeviceName,omitempty"`
	ApplicationVersion       string    `json:"ApplicationVersion,omitempty"`
	ServerID                 string    `json:"ServerId"`
	LastActivityDate         time.Time `json:"LastActivityDate"`
	IsActive                 bool      `json:"IsActive"`
	SupportsMediaControl     bool      `json:"SupportsMediaControl"`
	SupportsRemoteControl    bool      `json:"SupportsRemoteControl"`
	HasCustomDeviceName      bool      `json:"HasCustomDeviceName"`
	PlayableMediaTypes       []string  `json:"PlayableMediaTypes"`
	SupportedCommands        []string  `json:"SupportedCommands"`
	AdditionalUsers          []any     `json:"AdditionalUsers"`
	NowPlayingQueue          []any     `json:"NowPlayingQueue"`
	NowPlayingQueueFullItems []any     `json:"NowPlayingQueueFullItems"`

	PlayState       PlayerStateInfo  `json:"PlayState"`
	NowPlayingItem  *BaseItemDto     `json:"NowPlayingItem,omitempty"`
	TranscodingInfo *TranscodingInfo `json:"TranscodingInfo,omitempty"`

	// LastPlaybackCheckIn is required by the Kotlin SDK; Jellyfin sends the
	// zero time when the session has not reported playback.
	LastPlaybackCheckIn time.Time `json:"LastPlaybackCheckIn"`
}

// TrickplayInfo describes one trickplay resolution (BaseItemDto.Trickplay).
// ChapterInfo is a chapter of an item (Jellyfin's ChapterInfo).
type ChapterInfo struct {
	StartPositionTicks int64  `json:"StartPositionTicks"`
	Name               string `json:"Name"`
	ImageDateModified  string `json:"ImageDateModified"`
	ImageTag           string `json:"ImageTag,omitempty"`
}

type TrickplayInfo struct {
	Width          int `json:"Width"`
	Height         int `json:"Height"`
	TileWidth      int `json:"TileWidth"`
	TileHeight     int `json:"TileHeight"`
	ThumbnailCount int `json:"ThumbnailCount"`
	Interval       int `json:"Interval"` // milliseconds
	Bandwidth      int `json:"Bandwidth"`
}

// MediaSegmentDto is one entry of GET /MediaSegments/{itemId}.
type MediaSegmentDto struct {
	ID         string `json:"Id"`
	ItemID     string `json:"ItemId"`
	Type       string `json:"Type"` // Unknown | Commercial | Preview | Recap | Outro | Intro
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

// PlayerStateInfo is SessionInfoDto.PlayState.
type PlayerStateInfo struct {
	PositionTicks       *int64 `json:"PositionTicks,omitempty"`
	CanSeek             bool   `json:"CanSeek"`
	IsPaused            bool   `json:"IsPaused"`
	IsMuted             bool   `json:"IsMuted"`
	AudioStreamIndex    *int   `json:"AudioStreamIndex,omitempty"`
	SubtitleStreamIndex *int   `json:"SubtitleStreamIndex,omitempty"`
	MediaSourceID       string `json:"MediaSourceId,omitempty"`
	PlayMethod          string `json:"PlayMethod,omitempty"` // Transcode | DirectStream | DirectPlay
	RepeatMode          string `json:"RepeatMode"`
	PlaybackOrder       string `json:"PlaybackOrder"`
}

// TranscodingInfo describes how the server prepares the stream; clients show
// it in their playback info ("Remuxing", "Direct streaming", "Transcoding").
type TranscodingInfo struct {
	AudioCodec               string   `json:"AudioCodec,omitempty"`
	VideoCodec               string   `json:"VideoCodec,omitempty"`
	Container                string   `json:"Container,omitempty"`
	IsVideoDirect            bool     `json:"IsVideoDirect"`
	IsAudioDirect            bool     `json:"IsAudioDirect"`
	AudioChannels            *int     `json:"AudioChannels,omitempty"`
	CompletionPercentage     *float64 `json:"CompletionPercentage,omitempty"`
	Framerate                *float64 `json:"Framerate,omitempty"`
	HardwareAccelerationType string   `json:"HardwareAccelerationType,omitempty"`
	TranscodeReasons         []string `json:"TranscodeReasons"`
}
