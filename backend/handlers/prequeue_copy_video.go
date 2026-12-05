package handlers

import (
	"fmt"
	"slices"
	"strings"

	"novastream/models"
)

// A browser plays only the video codecs its MediaSource takes, and with
// video transcoding disabled server-wide the web player copies the video
// whatever it is: a VC-1 or MPEG-2 release then cannot play at all. The web
// client declares its codecs (PrequeueRequest.CopyVideoCodecs), and the
// prequeue skips candidates whose video is not among them.

// copyOnlyVideoCodecs returns the codecs a prequeue must keep to: the
// client's declared ones while video transcoding is disabled, nil when the
// server transcodes anyway or the client declared none.
func (h *PrequeueHandler) copyOnlyVideoCodecs(declared []string) []string {
	if len(declared) == 0 || h.configManager == nil {
		return nil
	}
	settings, err := h.configManager.Load()
	if err != nil || !settings.Transmux.DisableVideoTranscoding {
		return nil
	}
	var codecs []string
	for _, codec := range declared {
		switch c := strings.ToLower(strings.TrimSpace(codec)); c {
		case "h264", "hevc", "av1":
			if !slices.Contains(codecs, c) {
				codecs = append(codecs, c)
			}
		}
	}
	slices.Sort(codecs)
	return codecs
}

// copyVideoScope separates prepared streams by the codecs they were
// restricted to, so a stream picked for a client that plays anything is not
// handed to a browser that cannot.
func copyVideoScope(scope string, codecs []string) string {
	if len(codecs) == 0 {
		return scope
	}
	return scope + "|copyvideo:" + strings.Join(codecs, ",")
}

// videoPlayableAsCopy tells whether a probed stream's video is one of codecs
// in a form browsers decode (4:2:0; 8-bit for H.264).
func videoPlayableAsCopy(probe *models.VideoFullResult, codecs []string) error {
	if probe == nil {
		return fmt.Errorf("no video probe")
	}
	codec := strings.ToLower(strings.TrimSpace(probe.VideoCodec))
	switch codec {
	case "avc", "avc1":
		codec = "h264"
	case "h265", "hvc1", "hev1":
		codec = "hevc"
	}
	if !slices.Contains(codecs, codec) {
		return fmt.Errorf("video %q cannot play without transcoding (client plays %s)", probe.VideoCodec, strings.Join(codecs, ", "))
	}
	pixFmt := strings.ToLower(strings.TrimSpace(probe.VideoPixFmt))
	profile := strings.ToLower(strings.TrimSpace(probe.VideoProfile))
	if strings.Contains(profile, "4:2:2") || strings.Contains(profile, "4:4:4") || strings.Contains(profile, "rext") {
		return fmt.Errorf("video %s %s cannot play without transcoding", codec, probe.VideoProfile)
	}
	switch {
	case codec == "h264" && ((pixFmt != "" && pixFmt != "yuv420p") || strings.Contains(profile, "10")):
		return fmt.Errorf("video h264 %s/%s cannot play without transcoding", probe.VideoProfile, probe.VideoPixFmt)
	case codec != "h264" && pixFmt != "" && pixFmt != "yuv420p" && pixFmt != "yuv420p10le":
		return fmt.Errorf("video %s %s cannot play without transcoding", codec, probe.VideoPixFmt)
	}
	return nil
}

// copyVideoCodecsFor returns the codecs prequeue id is restricted to, read
// from its scope, so the prewarm service refreshing the entry keeps to them.
func (h *PrequeueHandler) copyVideoCodecsFor(id string) []string {
	if h.store == nil {
		return nil
	}
	entry, ok := h.store.Get(id)
	if !ok || entry == nil {
		return nil
	}
	return copyVideoCodecsInScope(entry.SettingsScopeKey)
}

func copyVideoCodecsInScope(scope string) []string {
	_, list, ok := strings.Cut(scope, "|copyvideo:")
	if !ok || list == "" {
		return nil
	}
	if i := strings.Index(list, "|"); i >= 0 {
		list = list[:i]
	}
	return strings.Split(list, ",")
}
