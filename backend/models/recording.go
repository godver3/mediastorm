package models

import "time"

type RecordingType string

const (
	RecordingTypeEPG       RecordingType = "epg"
	RecordingTypeTimeBlock RecordingType = "time_block"
)

type RecordingStatus string

const (
	RecordingStatusPending   RecordingStatus = "pending"
	RecordingStatusStarting  RecordingStatus = "starting"
	RecordingStatusRunning   RecordingStatus = "running"
	RecordingStatusCompleted RecordingStatus = "completed"
	RecordingStatusFailed    RecordingStatus = "failed"
	RecordingStatusCancelled RecordingStatus = "cancelled"
)

type Recording struct {
	ID                   string          `json:"id"`
	UserID               string          `json:"userId"`
	RuleID               string          `json:"ruleId,omitempty"`
	Type                 RecordingType   `json:"type"`
	Status               RecordingStatus `json:"status"`
	ChannelID            string          `json:"channelId"`
	TvgID                string          `json:"tvgId,omitempty"`
	ChannelName          string          `json:"channelName"`
	Title                string          `json:"title"`
	Description          string          `json:"description,omitempty"`
	SourceURL            string          `json:"sourceUrl"`
	StartAt              time.Time       `json:"startAt"`
	EndAt                time.Time       `json:"endAt"`
	PaddingBeforeSeconds int             `json:"paddingBeforeSeconds"`
	PaddingAfterSeconds  int             `json:"paddingAfterSeconds"`
	// PaddingCustom: the padding was changed after scheduling, so the rule
	// that scheduled it no longer sets it.
	PaddingCustom   bool       `json:"paddingCustom,omitempty"`
	OutputPath      string     `json:"outputPath,omitempty"`
	OutputSizeBytes int64      `json:"outputSizeBytes,omitempty"`
	ActualStartAt   *time.Time `json:"actualStartAt,omitempty"`
	ActualEndAt     *time.Time `json:"actualEndAt,omitempty"`
	Error           string     `json:"error,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
	ScheduleKey     string     `json:"-"`
	// Guide holds what the guide said about the programme when the
	// recording was scheduled (nil for time blocks and unknown programmes).
	Guide *RecordingGuide `json:"guide,omitempty"`
	// Keep is how long the recording is kept: a copy of its rule's when it
	// was scheduled (kept when the rule is deleted), "all" for single
	// recordings. "default" follows the server's default keep.
	Keep RecordingKeep `json:"keep"`
	// EffectiveKeep is Keep with "default" resolved to the server's default
	// keep (set in API responses only).
	EffectiveKeep *RecordingKeep `json:"effectiveKeep,omitempty"`
	// KeepGroup is the recordings "keep latest N" counts together: the ID of
	// the rule that scheduled it, kept when that rule is deleted.
	KeepGroup string `json:"keepGroup,omitempty"`
	// Protected recordings are never deleted automatically.
	Protected bool `json:"protected,omitempty"`
	// WatchedAt is when the recording's owner finished watching it.
	WatchedAt *time.Time `json:"watchedAt,omitempty"`
	// LastPlayedAt is when its owner last played it.
	LastPlayedAt *time.Time `json:"lastPlayedAt,omitempty"`
}

// RecordingKeepMode says which of a rule's recordings are kept.
type RecordingKeepMode string

const (
	// RecordingKeepDefault follows the server's default keep (setting
	// live.recordingStorage.defaultKeep), whatever it is at the time. New
	// rules get it unless they are given a keep.
	RecordingKeepDefault RecordingKeepMode = "default"
	// RecordingKeepAll keeps every recording until it is deleted.
	RecordingKeepAll RecordingKeepMode = "all"
	// RecordingKeepLatest keeps the N newest completed recordings.
	RecordingKeepLatest RecordingKeepMode = "latest"
	// RecordingKeepDays keeps recordings for N days after they ended.
	RecordingKeepDays RecordingKeepMode = "days"
	// RecordingKeepWatched keeps recordings until they have been watched.
	RecordingKeepWatched RecordingKeepMode = "watched"
	// RecordingKeepSpace keeps recordings until the space is needed.
	RecordingKeepSpace RecordingKeepMode = "space"
)

// MaxRecordingKeepN bounds the N of "keep latest N" and "keep N days".
const MaxRecordingKeepN = 1000

// RecordingKeep is a recording rule's retention: Mode, and N for the latest
// and days modes (0 otherwise).
type RecordingKeep struct {
	Mode RecordingKeepMode `json:"mode"`
	N    int               `json:"n,omitempty"`
}

// Effective is the keep with an empty mode read as "all".
func (k RecordingKeep) Effective() RecordingKeep {
	if k.Mode == "" {
		return RecordingKeep{Mode: RecordingKeepAll}
	}
	return k
}

// RuleKeep is a rule's keep with an empty mode read as "default" (a rule
// given no keep follows the server's default keep).
func (k RecordingKeep) RuleKeep() RecordingKeep {
	if k.Mode == "" {
		return RecordingKeep{Mode: RecordingKeepDefault}
	}
	return k
}

// Resolve is the keep that applies: "default" is serverDefault (never
// "default" itself; read as "all" if it is), an empty mode is "all".
func (k RecordingKeep) Resolve(serverDefault RecordingKeep) RecordingKeep {
	k = k.Effective()
	if k.Mode != RecordingKeepDefault {
		return k
	}
	serverDefault = serverDefault.Effective()
	if serverDefault.Mode == RecordingKeepDefault {
		return RecordingKeep{Mode: RecordingKeepAll}
	}
	return serverDefault
}

// CommercialBreak is a commercial break comskip found in a recording, in
// seconds from the start of the file.
type CommercialBreak struct {
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// RecordingGuide is the guide's description of a recorded programme, kept
// with the recording because the guide moves on (XMLTV fields).
type RecordingGuide struct {
	Image        string   `json:"image,omitempty"`        // <icon>, http(s) only
	EpisodeTitle string   `json:"episodeTitle,omitempty"` // <sub-title>
	Episode      string   `json:"episode,omitempty"`      // <episode-num>, e.g. "S12 E2/8"
	Year         int      `json:"year,omitempty"`         // <date>
	Categories   []string `json:"categories,omitempty"`
	Rating       string   `json:"rating,omitempty"`
}

type RecordingRuleMatchType string

const (
	RecordingRuleMatchTitle RecordingRuleMatchType = "title"
	RecordingRuleMatchRegex RecordingRuleMatchType = "regex"
)

// RecordingRule records every matching EPG airing. NewOnly skips airings the
// guide marks as reruns (see EPGProgram.New). Keep is which of its
// recordings are kept; "default" follows the server's default keep, which
// EffectiveKeep resolves (set in API responses only).
type RecordingRule struct {
	ID                   string                 `json:"id"`
	UserID               string                 `json:"userId"`
	MatchType            RecordingRuleMatchType `json:"matchType"`
	Pattern              string                 `json:"pattern"`
	ChannelID            string                 `json:"channelId,omitempty"`
	TvgID                string                 `json:"tvgId,omitempty"`
	ChannelName          string                 `json:"channelName,omitempty"`
	AllChannels          bool                   `json:"allChannels"`
	Enabled              bool                   `json:"enabled"`
	NewOnly              bool                   `json:"newOnly"`
	PaddingBeforeSeconds int                    `json:"paddingBeforeSeconds"`
	PaddingAfterSeconds  int                    `json:"paddingAfterSeconds"`
	Keep                 RecordingKeep          `json:"keep"`
	EffectiveKeep        *RecordingKeep         `json:"effectiveKeep,omitempty"`
	CreatedAt            time.Time              `json:"createdAt"`
	UpdatedAt            time.Time              `json:"updatedAt"`
}

type CreateRecordingRuleRequest struct {
	ProfileID            string                 `json:"profileId"`
	MatchType            RecordingRuleMatchType `json:"matchType"`
	Pattern              string                 `json:"pattern"`
	ChannelID            string                 `json:"channelId,omitempty"`
	TvgID                string                 `json:"tvgId,omitempty"`
	ChannelName          string                 `json:"channelName,omitempty"`
	AllChannels          bool                   `json:"allChannels"`
	NewOnly              bool                   `json:"newOnly,omitempty"`
	PaddingBeforeSeconds *int                   `json:"paddingBeforeSeconds,omitempty"`
	PaddingAfterSeconds  *int                   `json:"paddingAfterSeconds,omitempty"`
	Keep                 *RecordingKeep         `json:"keep,omitempty"`
}

type UpdateRecordingRuleRequest struct {
	ProfileID            string         `json:"profileId"`
	Enabled              *bool          `json:"enabled,omitempty"`
	NewOnly              *bool          `json:"newOnly,omitempty"`
	PaddingBeforeSeconds *int           `json:"paddingBeforeSeconds,omitempty"`
	PaddingAfterSeconds  *int           `json:"paddingAfterSeconds,omitempty"`
	Keep                 *RecordingKeep `json:"keep,omitempty"`
}

// RecordingStorage is the disk use of recordings and its limits, in bytes
// (0 limits are off).
type RecordingStorage struct {
	// UsedBytes is what all recordings take; ProfileUsedBytes what the
	// requested profile's take.
	UsedBytes        int64 `json:"usedBytes"`
	ProfileUsedBytes int64 `json:"profileUsedBytes"`
	// FreeBytes is the free space where recordings are written, when known.
	FreeBytes    int64 `json:"freeBytes"`
	FreeKnown    bool  `json:"freeKnown"`
	MaxBytes     int64 `json:"maxBytes"`
	MinFreeBytes int64 `json:"minFreeBytes"`
	// ShortfallBytes is how far the last retention pass left recordings
	// over the limits with nothing more it may delete for space (protected,
	// keep-all and other recordings alone are too many). FreeSpaceStuck: it
	// deleted for the free-space limit and free space has not followed, so
	// it deletes no more for that limit until it does.
	ShortfallBytes int64 `json:"shortfallBytes,omitempty"`
	FreeSpaceStuck bool  `json:"freeSpaceStuck,omitempty"`
	// ProfileOnly: the response covers the requested profile only (an
	// account's view), without the server's totals, free space and limits.
	ProfileOnly bool `json:"profileOnly,omitempty"`
	// DefaultKeep is the server's default keep: what rules and recordings
	// that keep "default" follow.
	DefaultKeep RecordingKeep `json:"defaultKeep"`
}

// RecordingKeepPreview is what making Keep the server's default keep would
// delete now, beyond what the current default deletes.
type RecordingKeepPreview struct {
	Keep       RecordingKeep `json:"keep"`
	Recordings int           `json:"recordings"`
	Bytes      int64         `json:"bytes"`
}

type RecordingSettings struct {
	PaddingBeforeSeconds *int `json:"paddingBeforeSeconds,omitempty"`
	PaddingAfterSeconds  *int `json:"paddingAfterSeconds,omitempty"`
}

type UpdateRecordingSettingsRequest struct {
	ProfileID            string `json:"profileId"`
	PaddingBeforeSeconds int    `json:"paddingBeforeSeconds"`
	PaddingAfterSeconds  int    `json:"paddingAfterSeconds"`
}

type RecordingListFilter struct {
	UserID          string
	Statuses        []RecordingStatus
	IncludeAll      bool
	Limit           int
	OnlyStartBefore *time.Time
	// OnlyStartAfter keeps recordings starting at or after this time.
	OnlyStartAfter *time.Time
}

type CreateEPGRecordingRequest struct {
	ProfileID            string `json:"profileId"`
	ChannelID            string `json:"channelId"`
	TvgID                string `json:"tvgId"`
	ChannelName          string `json:"channelName"`
	Title                string `json:"title"`
	Description          string `json:"description"`
	SourceURL            string `json:"sourceUrl"`
	Start                string `json:"start"`
	Stop                 string `json:"stop"`
	PaddingBeforeSeconds int    `json:"paddingBeforeSeconds"`
	PaddingAfterSeconds  int    `json:"paddingAfterSeconds"`
}

type CreateTimeBlockRecordingRequest struct {
	ProfileID            string `json:"profileId"`
	ChannelID            string `json:"channelId"`
	TvgID                string `json:"tvgId"`
	ChannelName          string `json:"channelName"`
	Title                string `json:"title"`
	Description          string `json:"description"`
	SourceURL            string `json:"sourceUrl"`
	Start                string `json:"start"`
	Stop                 string `json:"stop"`
	PaddingBeforeSeconds int    `json:"paddingBeforeSeconds"`
	PaddingAfterSeconds  int    `json:"paddingAfterSeconds"`
}
