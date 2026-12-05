package handlers

import (
	"fmt"
	"slices"
	"strings"

	"novastream/models"
	"novastream/services/playback"
)

// A browser plays only the video its MediaSource takes. The web client
// declares the codecs (PrequeueRequest.CopyVideoCodecs) and whether it
// shows HDR (CopyVideoHDR). With video transcoding disabled server-wide the
// web player copies the video whatever it is, so a VC-1 or MPEG-2 release
// cannot play at all: the prequeue skips such candidates. Otherwise, with
// Avoid Video Transcoding on, they are only put back: used when no
// candidate the browser plays validates.

// copyVideoPolicy is the video a prequeue keeps to.
type copyVideoPolicy struct {
	codecs []string // sorted; none: no restriction
	hdr    bool     // HDR10 (and Dolby Vision with an HDR10 base) plays
	strict bool     // skip other candidates rather than put them back
}

func (p copyVideoPolicy) active() bool { return len(p.codecs) > 0 }

// videoCopyPolicy returns the policy for a request's declared video:
// strict while video transcoding is disabled, a preference with Avoid
// Video Transcoding on, none otherwise.
func (h *PrequeueHandler) videoCopyPolicy(declared []string, hdr bool) copyVideoPolicy {
	if len(declared) == 0 || h.configManager == nil {
		return copyVideoPolicy{}
	}
	settings, err := h.configManager.Load()
	if err != nil {
		return copyVideoPolicy{}
	}
	policy := copyVideoPolicy{hdr: hdr, strict: settings.Transmux.DisableVideoTranscoding}
	if !policy.strict && !settings.Transmux.AvoidVideoTranscoding {
		return copyVideoPolicy{}
	}
	for _, codec := range declared {
		switch c := strings.ToLower(strings.TrimSpace(codec)); c {
		case "h264", "hevc", "av1":
			if !slices.Contains(policy.codecs, c) {
				policy.codecs = append(policy.codecs, c)
			}
		}
	}
	if len(policy.codecs) == 0 {
		return copyVideoPolicy{}
	}
	slices.Sort(policy.codecs)
	return policy
}

// copyVideoScope separates prepared streams by the video they were kept
// to, so a stream picked for a client that plays anything is not handed to
// a browser that cannot.
func copyVideoScope(scope string, policy copyVideoPolicy) string {
	if !policy.active() {
		return scope
	}
	marker := playback.PreferVideoScopeMarker
	if policy.strict {
		marker = playback.CopyVideoScopeMarker
	}
	list := strings.Join(policy.codecs, ",")
	if policy.hdr {
		list += "+hdr"
	}
	return scope + marker + list
}

// copyVideoPolicyFor returns the policy prequeue id keeps to, read from its
// scope, so the prewarm service renewing the entry keeps to it.
func (h *PrequeueHandler) copyVideoPolicyFor(id string) copyVideoPolicy {
	if h.store == nil {
		return copyVideoPolicy{}
	}
	entry, ok := h.store.Get(id)
	if !ok || entry == nil {
		return copyVideoPolicy{}
	}
	return copyVideoPolicyInScope(entry.SettingsScopeKey)
}

func copyVideoPolicyInScope(scope string) copyVideoPolicy {
	policy := copyVideoPolicy{strict: true}
	_, list, ok := strings.Cut(scope, playback.CopyVideoScopeMarker)
	if !ok {
		policy.strict = false
		_, list, ok = strings.Cut(scope, playback.PreferVideoScopeMarker)
	}
	if !ok {
		return copyVideoPolicy{}
	}
	if i := strings.Index(list, "|"); i >= 0 {
		list = list[:i]
	}
	list, policy.hdr = strings.CutSuffix(list, "+hdr")
	if list == "" {
		return copyVideoPolicy{}
	}
	policy.codecs = strings.Split(list, ",")
	return policy
}

// videoPlayableAsCopy tells whether a probed stream's video plays in the
// browser as it is: a declared codec in a form browsers decode (4:2:0;
// 8-bit for H.264), and HDR only where the browser shows it. Dolby Vision
// is copied without its RPU, so it needs an HDR10 base layer.
func videoPlayableAsCopy(probe *models.VideoFullResult, policy copyVideoPolicy) error {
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
	if !slices.Contains(policy.codecs, codec) {
		return fmt.Errorf("video %q needs transcoding (client plays %s)", probe.VideoCodec, strings.Join(policy.codecs, ", "))
	}
	pixFmt := strings.ToLower(strings.TrimSpace(probe.VideoPixFmt))
	profile := strings.ToLower(strings.TrimSpace(probe.VideoProfile))
	if strings.Contains(profile, "4:2:2") || strings.Contains(profile, "4:4:4") || strings.Contains(profile, "rext") {
		return fmt.Errorf("video %s %s needs transcoding", codec, probe.VideoProfile)
	}
	switch {
	case codec == "h264" && ((pixFmt != "" && pixFmt != "yuv420p") || strings.Contains(profile, "10")):
		return fmt.Errorf("video h264 %s/%s needs transcoding", probe.VideoProfile, probe.VideoPixFmt)
	case codec != "h264" && pixFmt != "" && pixFmt != "yuv420p" && pixFmt != "yuv420p10le":
		return fmt.Errorf("video %s %s needs transcoding", codec, probe.VideoPixFmt)
	}
	switch {
	case probe.HasDolbyVision && !probe.HasHDR10 && !probe.HasHLG:
		return fmt.Errorf("Dolby Vision without an HDR10 or HLG base layer needs transcoding")
	case (probe.HasHDR10 || probe.HasHLG || probe.HasDolbyVision) && (!policy.hdr || codec == "h264"):
		return fmt.Errorf("HDR video needs tone mapping for this client")
	}
	return nil
}

// readyEntryPlaysAsCopy tells whether the ready stream prepared under scope
// (without the copy-video restriction: continue watching, another device)
// plays for policy as it is, so a request keeping to policy can use it.
func (h *PrequeueHandler) readyEntryPlaysAsCopy(titleID, userID, scope string, target *models.EpisodeReference, policy copyVideoPolicy) bool {
	if h.store == nil || !policy.active() {
		return false
	}
	entry, ok := h.store.GetByTitleUserScopeForPlayback(titleID, userID, scope)
	if !ok || entry == nil || entry.Status != playback.PrequeueStatusReady || entry.StreamPath == "" || entry.VideoCodec == "" {
		return false
	}
	if !prequeueEpisodeMatches(target, entry.TargetEpisode) {
		return false
	}
	probe := &models.VideoFullResult{
		VideoCodec: entry.VideoCodec, VideoPixFmt: entry.VideoPixFmt, VideoProfile: entry.VideoProfile,
		HasDolbyVision: entry.HasDolbyVision, HasHDR10: entry.HasHDR10, HasHLG: entry.HasHLG,
	}
	return videoPlayableAsCopy(probe, policy) == nil
}
