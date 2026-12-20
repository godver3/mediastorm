package jellyfinbridge

import (
	"novastream/internal/jellyfinbridge/dto"
	"novastream/services/playback"
	"strings"
)

// streamContainer is the stream's container: from the file name, else from
// the probe ("" when neither tells).
func streamContainer(status *playback.PrequeueStatusResponse, probe *mediaProbe) string {
	if c := containerFromPath(status); c != "" {
		return c
	}
	if probe != nil {
		return containerFromFormat(probe.FormatName)
	}
	return ""
}

func containerFromPath(status *playback.PrequeueStatusResponse) string {
	if status == nil {
		return ""
	}
	path := strings.ToLower(firstNonEmpty(status.DisplayName, status.StreamPath))
	if i := strings.Index(path, "?"); i >= 0 {
		path = path[:i]
	}
	for _, ext := range []string{"mkv", "mp4", "m4v", "avi", "ts", "webm", "mov"} {
		if strings.HasSuffix(path, "."+ext) {
			return ext
		}
	}
	return ""
}

// mediaStreamsFromStatus maps prequeue track info to Jellyfin MediaStreams.
// Indexes are container (ffprobe) stream numbers, which is what both
// Jellyfin clients and mediastorm's HLS audioTrack/subtitleTrack use.
func mediaStreamsFromStatus(status *playback.PrequeueStatusResponse) []dto.MediaStream {
	streams := []dto.MediaStream{}
	if status == nil {
		return streams
	}
	// The codec stays unknown until the stream is probed (applyProbe).
	video := dto.MediaStream{Type: "Video", Index: 0, DisplayTitle: "Video", IsDefault: true}
	switch {
	case status.HasDolbyVision:
		video.VideoRange, video.VideoRangeType, video.DisplayTitle = "HDR", dvRangeType(status), "Dolby Vision"
	case status.HasHDR10:
		video.VideoRange, video.VideoRangeType, video.DisplayTitle = "HDR", "HDR10", "HDR10"
	default:
		video.VideoRange, video.VideoRangeType = "SDR", "SDR"
	}
	streams = append(streams, video)
	for _, a := range status.AudioTracks {
		streams = append(streams, dto.MediaStream{
			Type:         "Audio",
			Index:        a.Index,
			Codec:        a.Codec,
			Language:     a.Language,
			Title:        a.Title,
			DisplayTitle: trackTitle(a.Language, a.Title, strings.ToUpper(a.Codec)),
			Profile:      a.Profile,
		})
	}
	for _, sub := range status.SubtitleTracks {
		idx := subtitleTrackIndex(sub)
		streams = append(streams, dto.MediaStream{
			Type:                 "Subtitle",
			Index:                idx,
			Codec:                sub.Codec,
			Language:             sub.Language,
			Title:                sub.Title,
			DisplayTitle:         trackTitle(sub.Language, sub.Title, strings.ToUpper(sub.Codec)),
			IsForced:             sub.Forced,
			IsTextSubtitleStream: !sub.IsBitmap,
		})
	}
	return streams
}

func trackTitle(lang, title, codec string) string {
	parts := []string{}
	if lang != "" && lang != "und" {
		parts = append(parts, strings.ToUpper(lang))
	}
	if title != "" {
		parts = append(parts, title)
	}
	if codec != "" {
		parts = append(parts, codec)
	}
	if len(parts) == 0 {
		return "Unknown"
	}
	return strings.Join(parts, " - ")
}
