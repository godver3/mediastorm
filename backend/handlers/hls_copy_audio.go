package handlers

import (
	"slices"
	"strings"
)

// passesAudio reports whether a stable copy session's client plays codec
// unconverted in the session's container.
func (session *HLSSession) passesAudio(codec string) bool {
	if session.audioTranscodingDisabled() {
		return true
	}
	return slices.Contains(session.CopyPlan.copyAudioCodecs(session.ClientCaps), codec)
}

// stableCopyAudioNeedsAAC reports whether a stable copy session converts the
// selected audio to AAC: a codec the client does not play, or, for the /watch
// web player, AAC with more channels than it declared (two: MSE plays
// multichannel AAC unreliably; an unknown count counts as more). Other clients
// (the Jellyfin bridge) keep their AAC copied, as before.
func stableCopyAudioNeedsAAC(selected audioStreamInfo, session *HLSSession) bool {
	if session.clientDisallowsAudioCopy() {
		return true
	}
	if selected.Codec != "aac" {
		return !session.passesAudio(selected.Codec)
	}
	caps := session.ClientCaps
	if session.audioTranscodingDisabled() || !caps.webFallback() || caps.MaxAudioChannels <= 0 {
		return false
	}
	return selected.Channels <= 0 || selected.Channels > caps.MaxAudioChannels
}

// clientDisallowsAudioCopy reports whether the client asked for its audio
// converted (HLSClientCaps.NoAudioCopy) and the session may convert it.
func (session *HLSSession) clientDisallowsAudioCopy() bool {
	return session != nil && session.ClientCaps != nil && session.ClientCaps.NoAudioCopy && !session.audioTranscodingDisabled()
}

// audioTranscodingDisabled reports whether the session must keep its audio
// as it is ("Disable Audio Transcoding": server-wide, or the Jellyfin bridge's).
func (session *HLSSession) audioTranscodingDisabled() bool {
	return session != nil && (session.NoAudioEncode || session.ClientCaps.forceAudioCopy())
}

// audioUnfitForSegments tells whether an audio codec cannot be stored in HLS
// segments (fMP4 or MPEG-TS) as it is, so it is converted even with audio
// transcoding disabled: Blu-ray and DVD PCM.
func audioUnfitForSegments(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pcm_bluray", "pcm_dvd":
		return true
	}
	return false
}
