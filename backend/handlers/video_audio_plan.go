package handlers

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
)

// determineAudioPlanWithLanguage selects an audio track, preferring tracks matching the
// specified language. When preferredLanguage is set, it uses the same priority logic as
// track_helper.go: compatible codec + language match > incompatible codec + language match > first compatible.
func determineAudioPlanWithLanguage(meta *ffprobeOutput, forceAAC bool, preferredLanguage string) audioPlan {
	if meta == nil {
		if forceAAC {
			return audioPlan{mode: audioPlanTranscode, reason: "no metadata; forcing AAC"}
		}
		return audioPlan{mode: audioPlanNone, reason: "no metadata"}
	}

	// Collect audio streams for language-aware selection
	var audioStreams []*ffprobeStream
	for i := range meta.Streams {
		stream := &meta.Streams[i]
		if strings.EqualFold(stream.CodecType, "audio") {
			audioStreams = append(audioStreams, stream)
		}
	}

	if len(audioStreams) == 0 {
		if forceAAC {
			return audioPlan{mode: audioPlanTranscode, reason: "target requires AAC audio but no audio streams detected"}
		}
		return audioPlan{mode: audioPlanNone, reason: "no audio streams detected"}
	}

	normalizedPref := strings.ToLower(strings.TrimSpace(preferredLanguage))

	// Helper to check language match
	matchesLang := func(stream *ffprobeStream) bool {
		if normalizedPref == "" {
			return false
		}
		lang := strings.ToLower(strings.TrimSpace(normalizeTag(stream.Tags, "language")))
		title := strings.ToLower(strings.TrimSpace(normalizeTag(stream.Tags, "title")))
		// Exact match
		if lang == normalizedPref || title == normalizedPref {
			return true
		}
		// Partial match
		if lang != "" && (strings.Contains(lang, normalizedPref) || strings.Contains(normalizedPref, lang)) {
			return true
		}
		return false
	}

	// Helper to check if codec is copyable
	isCopyable := func(stream *ffprobeStream) bool {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		_, ok := copyableAudioCodecs[codec]
		return ok
	}

	// Helper to check if this is a commentary track
	isCommentary := func(stream *ffprobeStream) bool {
		title := strings.ToLower(strings.TrimSpace(normalizeTag(stream.Tags, "title")))
		return strings.Contains(title, "commentary") ||
			strings.Contains(title, "isolated score") ||
			strings.Contains(title, "music only") ||
			strings.Contains(title, "score only")
	}

	// If we have a language preference, use language-aware selection
	if normalizedPref != "" {
		// Pass 1: Compatible codec matching language, skipping commentary
		for _, stream := range audioStreams {
			if matchesLang(stream) && isCopyable(stream) && !isCommentary(stream) {
				codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
				videoTracef("[metadata] selected compatible audio track %d (%s) for language %q", stream.Index, codec, preferredLanguage)
				return audioPlan{mode: audioPlanCopy, stream: stream, reason: fmt.Sprintf("compatible codec %s matching language %s", codec, preferredLanguage)}
			}
		}

		// Pass 2: Non-compatible codec matching language, skipping commentary (will need transcode)
		for _, stream := range audioStreams {
			if matchesLang(stream) && !isCommentary(stream) {
				codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
				videoTracef("[metadata] selected incompatible audio track %d (%s) for language %q - needs transcode", stream.Index, codec, preferredLanguage)
				return audioPlan{mode: audioPlanTranscode, stream: stream, reason: fmt.Sprintf("codec %s matching language %s requires transcoding", codec, preferredLanguage)}
			}
		}

		// Pass 3: Compatible codec matching language, including commentary
		for _, stream := range audioStreams {
			if matchesLang(stream) && isCopyable(stream) {
				codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
				videoTracef("[metadata] selected compatible audio track %d (%s, commentary) for language %q", stream.Index, codec, preferredLanguage)
				return audioPlan{mode: audioPlanCopy, stream: stream, reason: fmt.Sprintf("compatible codec %s matching language %s (commentary)", codec, preferredLanguage)}
			}
		}

		// Pass 4: Any codec matching language, including commentary
		for _, stream := range audioStreams {
			if matchesLang(stream) {
				codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
				videoTracef("[metadata] selected audio track %d (%s, commentary) for language %q - needs transcode", stream.Index, codec, preferredLanguage)
				return audioPlan{mode: audioPlanTranscode, stream: stream, reason: fmt.Sprintf("codec %s matching language %s requires transcoding", codec, preferredLanguage)}
			}
		}

		// No language match found, fall through to default selection
		videoTracef("[metadata] no audio track found for language %q, falling back to default selection", preferredLanguage)
	}

	// Default selection: first compatible codec (original behavior)
	for _, stream := range audioStreams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))
		if forceAAC {
			if codec == "aac" {
				return audioPlan{mode: audioPlanCopy, stream: stream, reason: "AAC audio already compatible"}
			}
			continue
		}
		if isCopyable(stream) {
			return audioPlan{mode: audioPlanCopy, stream: stream, reason: "copy-compatible audio codec"}
		}
	}

	// No copyable codec found, use first audio stream
	firstAudio := audioStreams[0]
	codec := strings.ToLower(strings.TrimSpace(firstAudio.CodecName))
	if forceAAC {
		return audioPlan{mode: audioPlanTranscode, stream: firstAudio, reason: "target requires AAC audio"}
	}
	return audioPlan{mode: audioPlanTranscode, stream: firstAudio, reason: fmt.Sprintf("audio codec %s requires transcoding", codec)}
}

func buildArgsWithProbe(inputURL, videoMap string, plan audioPlan, subtitleMaps []string, movflags string, videoCodec string, hasDV bool, dvProfile string) []string {
	args := []string{"-nostdin", "-loglevel", "error", "-i", inputURL}

	if strings.TrimSpace(videoMap) == "" {
		videoMap = "0:v:0"
	}
	args = append(args, "-map", videoMap)

	// Map ALL audio streams instead of just one
	if plan.stream != nil {
		args = append(args, "-map", "0:a")
	}

	// Map text-based subtitle streams that can be converted to mov_text
	// Skip bitmap-based subtitles (pgs, dvdsub, etc.) as they can't be embedded in MP4
	// (by stream index from the probe: "0:s:m:codec_name:..." is a metadata-tag
	// specifier, matches nothing, and current ffmpeg rejects it even with "?").
	for _, m := range subtitleMaps {
		args = append(args, "-map", m)
	}
	args = append(args, "-dn", "-c:v", "copy")

	if shouldTagHevcAsHvc1(videoCodec) {
		if hasDV {
			// Use dvh1 tag for Dolby Vision HEVC in MP4
			// dvh1 = Dolby Vision with backward-compatible HDR10 base layer
			// -strict unofficial enables dvcC box generation
			// hevc_metadata fixes VUI for sources with incorrect color metadata (e.g., bt709 instead of bt2020/PQ)
			args = append(args, "-strict", "unofficial", "-tag:v", "dvh1", "-bsf:v", "hevc_metadata=colour_primaries=9:transfer_characteristics=16:matrix_coefficients=9")
			videoTracef("[video] Using dvh1 tag for Dolby Vision content (profile: %s)", dvProfile)
		} else {
			args = append(args, "-tag:v", "hvc1")
		}
	}

	switch plan.mode {
	case audioPlanCopy:
		if plan.stream != nil {
			args = append(args, "-c:a", "copy")
		} else {
			args = append(args, "-an")
		}
	case audioPlanTranscode:
		if plan.stream != nil {
			// Transcode first audio stream to AAC, copy others
			args = append(args, "-c:a:0", "aac", "-b:a:0", "192k", "-c:a:1", "copy")
		} else {
			args = append(args, "-an")
		}
	case audioPlanNone:
		args = append(args, "-an")
	default:
		args = append(args, "-c:a", "copy")
	}

	// Convert text-based subtitles to mov_text for MP4 compatibility
	if len(subtitleMaps) > 0 {
		args = append(args, "-c:s", "mov_text", "-disposition:s", "0")
	}

	if strings.TrimSpace(movflags) == "" {
		movflags = computeMovflags(plan)
	}
	args = appendStreamingOutputArgs(args, movflags)
	return args
}

// textSubtitleMaps returns "-map" targets for the text subtitle streams that
// can be converted to mov_text; bitmap tracks (PGS, DVD) cannot go into MP4.
func textSubtitleMaps(meta *ffprobeOutput) []string {
	if meta == nil {
		return nil
	}
	var maps []string
	for _, st := range meta.Streams {
		if !strings.EqualFold(st.CodecType, "subtitle") {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(st.CodecName)) {
		case "subrip", "srt", "ass", "ssa", "mov_text", "webvtt", "text":
			maps = append(maps, fmt.Sprintf("0:%d", st.Index))
		}
	}
	return maps
}

func buildLegacyArgs(inputURL, movflags string, forceAAC bool, videoCodec string, hasDV bool, dvProfile string) []string {
	args := []string{"-nostdin", "-loglevel", "error", "-i", inputURL, "-map", "0:v"}
	// Without a probe the codecs are unknown, so map the first audio stream
	// (if any) and always transcode it to AAC, which MP4 accepts; subtitles
	// are left out because a bitmap track would fail the MP4 muxer.
	args = append(args, "-map", "0:a:0?")
	args = append(args,
		"-dn",
		"-c:v", "copy",
	)
	if shouldTagHevcAsHvc1(videoCodec) {
		if hasDV {
			// -strict unofficial enables dvcC box, hevc_metadata fixes color VUI for sources with wrong metadata
			args = append(args, "-strict", "unofficial", "-tag:v", "dvh1", "-bsf:v", "hevc_metadata=colour_primaries=9:transfer_characteristics=16:matrix_coefficients=9")
			videoTracef("[video] Using dvh1 tag for Dolby Vision content (legacy mode, profile: %s)", dvProfile)
		} else {
			args = append(args, "-tag:v", "hvc1")
		}
	}
	args = append(args, "-c:a", "aac", "-b:a", "192k")
	if strings.TrimSpace(movflags) == "" {
		movflags = strings.Join([]string{"frag_keyframe", "separate_moof", "omit_tfhd_offset", "default_base_moof", "empty_moov"}, "+")
	}
	args = appendStreamingOutputArgs(args, movflags)
	return args
}

func appendStreamingOutputArgs(args []string, movflags string) []string {
	flags := strings.TrimSpace(movflags)
	if flags == "" {
		// Use iOS-friendly fragmented MP4 flags
		flags = strings.Join([]string{"frag_keyframe", "empty_moov", "default_base_moof", "isml+dash"}, "+")
	}
	args = append(args,
		"-movflags", flags,
		"-muxdelay", "0",
		"-muxpreload", "0",
		"-frag_duration", "500000", // 500ms fragments for better iOS compatibility
		"-min_frag_duration", "500000",
		"-f", "mp4",
		"pipe:1",
	)
	return args
}

const (
	// dlnaMaxWidth and dlnaMaxHeight bound the H.264 output for legacy DLNA
	// renderers. Their AVC level 4.0 decoders top out at the 1080p box, and a
	// height-only cap would hand an ultra-wide source a 2578-pixel-wide frame.
	dlnaMaxWidth  = 1920
	dlnaMaxHeight = 1080
	// dlnaMaxAudioChannels is the AC3 encoder's ceiling (5.1).
	dlnaMaxAudioChannels = 6
	// dlnaAC3Bitrate is comfortably inside AC3's 640 kbps limit at 5.1.
	dlnaAC3Bitrate = "448k"
)

// mpegTsEncodeInput is the probe-derived shape of one legacy DLNA transcode.
// Zero values are the "probe unavailable" case and stay safe: the scaler is
// applied (it never upscales) and the audio is downmixed.
type mpegTsEncodeInput struct {
	inputURL string
	videoMap string
	// audioMap is empty when the source has no audio stream to carry.
	audioMap       string
	sourceWidth    int
	sourceHeight   int
	audioChannels  int
	hdr            bool
	sourceTransfer string
}

// buildMpegTsArgs assembles the complete ffmpeg invocation for the legacy DLNA
// output: H.264 + AC3 in a 188-byte transport stream. Nothing is stream copied —
// these renderers accept exactly one video and one audio codec — so the encoder
// selection, HDR tone mapping and downscale all come from the same hardware
// plan the HLS web path uses.
func buildMpegTsArgs(in mpegTsEncodeInput, caps HWAccelCaps) []string {
	maxWidth, maxHeight := dlnaMaxWidth, dlnaMaxHeight
	if in.sourceWidth > 0 && in.sourceHeight > 0 &&
		in.sourceWidth <= dlnaMaxWidth && in.sourceHeight <= dlnaMaxHeight {
		// Already inside the renderer's decode box, so drop the scaler entirely
		// rather than round-tripping a 720p source through it.
		maxWidth, maxHeight = 0, 0
	}

	encode := buildVideoEncodePlanWithLimits(caps, in.hdr, maxWidth, maxHeight, 0, in.sourceTransfer)
	if in.hdr && !encode.Tonemapped {
		warnMissingTonemapOnce()
	}

	args := make([]string, 0, 40)
	args = append(args, "-nostdin", "-loglevel", "error")
	// Hardware device initialization has to precede -i.
	args = append(args, encode.GlobalArgs...)
	args = append(args, "-i", in.inputURL)

	videoMap := strings.TrimSpace(in.videoMap)
	if videoMap == "" {
		videoMap = "0:v:0"
	}
	args = append(args, "-map", videoMap)
	if in.audioMap != "" {
		args = append(args, "-map", in.audioMap)
	}
	// MPEG-TS cannot carry the text subtitle codecs these sources ship, and a
	// legacy demuxer gives up on elementary streams it does not recognize, so
	// only video and audio are mapped.
	args = append(args, "-sn", "-dn")

	if encode.Filter != "" {
		args = append(args, "-vf", encode.Filter)
	}
	args = append(args, encode.EncoderArgs...)

	if in.audioMap == "" {
		args = append(args, "-an")
	} else {
		args = append(args, "-c:a", "ac3", "-b:a", dlnaAC3Bitrate)
		if in.audioChannels > dlnaMaxAudioChannels || in.audioChannels <= 0 {
			// The AC3 encoder stops at 5.1: a 7.1 source (or an unknown layout,
			// which may well be 7.1) aborts the whole stream without a downmix.
			args = append(args, "-ac", strconv.Itoa(dlnaMaxAudioChannels))
		}
	}

	return appendMpegTsOutputArgs(args)
}

// appendMpegTsOutputArgs closes out a 188-byte MPEG-TS pipe. This is the
// MPEG-TS sibling of appendStreamingOutputArgs; -movflags is MP4-only and
// FFmpeg warns or errors when it is passed to another muxer.
func appendMpegTsOutputArgs(args []string) []string {
	return append(args,
		// Renderers that parse the stream late still need to find a PAT/PMT.
		"-mpegts_flags", "+resend_headers",
		"-muxdelay", "0",
		"-muxpreload", "0",
		"-f", "mpegts",
		"pipe:1",
	)
}

var missingTonemapWarning sync.Once

// warnMissingTonemapOnce reports the absence of a tone-map filter once per
// process. A washed-out picture beats a refused stream, so the transcode goes
// ahead without tone mapping.
func warnMissingTonemapOnce() {
	missingTonemapWarning.Do(func() {
		log.Printf("[video] no tone-map filter available in this FFmpeg build; HDR sources stream to SDR renderers untone-mapped")
	})
}

// sourceNeedsToneMapping reports whether a video stream carries HDR signalling
// an SDR renderer cannot interpret, along with the source transfer function so
// HLG is tone mapped from the right curve. detectDolbyVision already covers DV
// RPUs plus PQ/HLG on HEVC; the raw transfer check catches HDR10 carried by
// other codecs.
func sourceNeedsToneMapping(stream *ffprobeStream) (bool, string) {
	if stream == nil {
		return false, ""
	}
	transfer := strings.ToLower(strings.TrimSpace(stream.ColorTransfer))
	if hasDV, _, hdrFormat := detectDolbyVision(stream); hasDV || hdrFormat != "" {
		return true, transfer
	}
	return transfer == "smpte2084" || transfer == "arib-std-b67", transfer
}

// copyTransmuxAudio turns the legacy transmux's AAC encode into a copy (audio
// transcoding disabled), with the MP4 muxer's experimental codecs allowed.
func copyTransmuxAudio(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "-c:a" && i+1 < len(args) && args[i+1] == "aac" {
			out = append(out, "-c:a", "copy")
			i++
			if i+2 < len(args) && args[i+1] == "-b:a" {
				i += 2
			}
			continue
		}
		out = append(out, args[i])
	}
	return withOutputOption(out, "-strict", "experimental")
}

// withOutputOption inserts an output option before the output (the last argument).
func withOutputOption(args []string, option ...string) []string {
	if len(args) == 0 {
		return append(args, option...)
	}
	out := make([]string, 0, len(args)+len(option))
	out = append(out, args[:len(args)-1]...)
	out = append(out, option...)
	return append(out, args[len(args)-1])
}

// videoTranscodingDisabled reports the server-wide "Disable Video Transcoding" setting.
func (h *VideoHandler) videoTranscodingDisabled() bool {
	if h.configManager == nil {
		return false
	}
	settings, err := h.configManager.Load()
	return err == nil && settings.Transmux.DisableVideoTranscoding
}
