package handlers

import (
	"fmt"
	"log"
	"strings"
)

func (tr *transcodeRun) buildVideoArgs() {
	if tr.session.PlaybackTarget == "web" && tr.session.SubtitleTrackIndex >= 0 && !tr.stableCopyMode {
		if stream, ok := selectedTextSubtitleStream(tr.subtitleStreams, tr.session.SubtitleTrackIndex); ok {
			tr.webSubtitleRendition = true
			tr.webSubtitleAbsIndex = stream.Index
		}
	}
	if tr.webSubtitleRendition {
		log.Printf("[hls] session %s: same-pass synced WebVTT subtitle enabled for stream %d", tr.session.ID, tr.webSubtitleAbsIndex)
	}
	tr.session.mu.Lock()
	tr.session.UsesSubtitleRendition = tr.webSubtitleRendition
	tr.session.mu.Unlock()

	// Independent setpts/asetpts only when there is no same-pass VTT sharing the demuxer clock.
	applyWebSeekPTSFilters := !tr.stableCopyMode && !tr.session.NoVideoEncode && webSeekPTSFiltersNeeded(tr.session.PlaybackTarget, tr.session.TranscodingOffset, tr.webSubtitleRendition)
	if webSeekTimelineResetNeeded(tr.session.PlaybackTarget, tr.session.TranscodingOffset) && tr.webSubtitleRendition {
		log.Printf("[hls] session %s: skipping setpts/asetpts so same-pass WebVTT stays on the shared demuxer timeline", tr.session.ID)
	}

	// Check if video codec is compatible with iOS (H.264/HEVC only)
	// Legacy codecs like MPEG-4 Part 2 (XviD/DivX), MPEG-2, etc. need transcoding
	tr.needsVideoTranscode = false
	tr.videoCodec = ""
	if tr.session.ProbeData != nil {
		tr.videoCodec = tr.session.ProbeData.VideoCodec
		// A stable copy session copies whatever its plan accepted (AV1 too).
		tr.needsVideoTranscode = IsIncompatibleVideoCodec(tr.videoCodec) && !tr.stableCopyMode
	}
	if tr.stableCastMode {
		tr.needsVideoTranscode = true
		pixFmt, profile := "", ""
		if tr.session.ProbeData != nil {
			pixFmt, profile = tr.session.ProbeData.VideoPixFmt, tr.session.ProbeData.VideoProfile
		}
		log.Printf("[hls] session %s: cast stable timeline requires deterministic H.264 segments; transcoding codec=%q pix_fmt=%q profile=%q",
			tr.session.ID, tr.videoCodec, pixFmt, profile)
	}
	// A stable copy session was planned for its client at creation; its video
	// is always copied.
	if tr.session.PlaybackTarget == "web" && !isBrowserCopyCompatibleVideo(tr.session.ProbeData) && !tr.stableCopyMode {
		tr.needsVideoTranscode = true
		if tr.session.ProbeData != nil {
			log.Printf("[hls] session %s: web target requires browser-compatible video; transcoding codec=%q pix_fmt=%q profile=%q to H.264",
				tr.session.ID, tr.session.ProbeData.VideoCodec, tr.session.ProbeData.VideoPixFmt, tr.session.ProbeData.VideoProfile)
		} else {
			log.Printf("[hls] session %s: web target has no video probe data; transcoding to H.264", tr.session.ID)
		}
	}
	if tr.forceVideoTranscodeForWebSubtitleSeek {
		tr.needsVideoTranscode = true
		log.Printf("[hls] session %s: web subtitle seek/resume requires video transcode for accurate subtitle sync", tr.session.ID)
	}
	if tr.burn.input != "" {
		// The video is mapped from the graph drawing the subtitle: it is
		// encoded with the plan made before the input.
		tr.needsVideoTranscode = true
	}
	// setpts requires decode; force a web re-encode on mid-file starts even for copy-compatible
	// H.264 so we can reset the A/V clock after input -ss (skipped when same-pass VTT is active).
	if applyWebSeekPTSFilters && !tr.needsVideoTranscode {
		tr.needsVideoTranscode = true
		// Prefer software here: hardware device init must precede -i, and we are past that point.
		tr.useWebEncodePlan = false
		log.Printf("[hls] session %s: web seek/resume forces video transcode for PTS reset", tr.session.ID)
	}
	if tr.needsVideoTranscode && tr.session.NoVideoEncode {
		// Video transcoding is disabled server-wide: the video is copied whatever the player decodes.
		tr.needsVideoTranscode = false
		log.Printf("[hls] session %s: video transcoding is disabled; copying codec=%q", tr.session.ID, tr.videoCodec)
	}

	if tr.needsVideoTranscode {
		// Transcode video to H.264 when the source is incompatible or accurate web subtitle seeking
		// requires decoding away keyframe pre-roll.
		// Use ultrafast preset + zerolatency tune for fastest possible startup
		// Quality is slightly lower than veryfast but startup is significantly faster
		if tr.useWebEncodePlan {
			// Web player path: GPU-accelerated H.264 encode (when available) plus
			// HDR/DV -> SDR tone mapping. webEncodePlan was built above so its
			// device-init globals could precede -i.
			vf := tr.webEncodePlan.Filter
			if applyWebSeekPTSFilters {
				vf = withWebSeekVideoPTSReset(vf)
			}
			if tr.burn.input != "" {
				after := tr.webEncodePlan.Upload
				if applyWebSeekPTSFilters {
					after = withWebSeekVideoPTSReset(after) // after the overlay: the subtitle keeps the input clock
				}
				tr.args = append(tr.args, "-filter_complex", burnSubtitleFilter(tr.session.ProbeData, tr.burn, tr.webEncodePlan.pictureFilter(), after))
			} else if vf != "" {
				tr.args = append(tr.args, "-vf", vf)
			}
			tr.args = append(tr.args, tr.webEncodePlan.EncoderArgs...)
			tr.args = append(tr.args,
				"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%.3f)", hlsSegmentDuration),
				"-threads", "0", // Ignored by hardware encoders; used by libx264.
			)
			tr.session.mu.Lock()
			tr.session.TonemappedToSDR = tr.webEncodePlan.Tonemapped
			tr.session.mu.Unlock()
			log.Printf("[hls] session %s: transcoding to H.264 via %s (hwEncode=%v, tonemapped=%v)",
				tr.session.ID, tr.webEncodePlan.Kind, tr.webEncodePlan.HardwareEncode, tr.webEncodePlan.Tonemapped)
		} else {
			// Native/live transcode of an incompatible codec — CPU H.264, no tone mapping.
			// Also used for late web seek PTS-reset when a hardware plan was not prepared pre-input.
			if tr.forceVideoTranscodeForWebSubtitleSeek {
				log.Printf("[hls] session %s: transcoding video codec %q to H.264 for accurate web subtitle seek/resume (ultrafast)", tr.session.ID, tr.videoCodec)
			} else {
				log.Printf("[hls] session %s: video transcode required for codec %q, transcoding to H.264 (ultrafast)", tr.session.ID, tr.videoCodec)
			}
			if applyWebSeekPTSFilters {
				tr.args = append(tr.args, "-vf", "setpts=PTS-STARTPTS,format=yuv420p")
			}
			tr.args = append(tr.args,
				"-c:v", "libx264",
				"-preset", "ultrafast",
				"-tune", "zerolatency",
				"-crf", "23",
				"-profile:v", "high",
				"-level", "4.1",
				"-pix_fmt", "yuv420p",
				"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%.3f)", hlsSegmentDuration),
				"-threads", "0", // Use all available CPU cores
			)
		}
		// When transcoding video for fMP4, also check if audio needs transcoding
		// MP3 audio doesn't work well in fMP4 containers on iOS - must use AAC
		if len(tr.audioStreams) > 0 && tr.audioStreams[0].Codec == "mp3" && !tr.session.audioTranscodingDisabled() {
			log.Printf("[hls] session %s: MP3 audio detected with video transcode (fMP4), forcing AAC transcoding", tr.session.ID)
			tr.forceAAC = true
		}
	} else if tr.stableCopyMode {
		tr.session.mu.RLock()
		dvFailed, colorFailed := tr.session.DVDisabled, tr.session.HDRMetadataDisabled
		tr.session.mu.RUnlock()
		tr.args = append(tr.args, tr.session.CopyPlan.videoCopyArgs(dvFailed, colorFailed)...)

	} else {
		tr.args = append(tr.args,
			"-c:v", "copy", // Copy video codec (H.264/HEVC compatible)
		)
	}

	// For Dolby Vision and HDR10, we MUST use fMP4 segments (not MPEG-TS)
	// - DV: preserves Dolby Vision metadata
	// - HDR10: iOS AVPlayer can't properly decode HEVC in MPEG-TS segments

	tr.needsFmp4 = tr.session.HasDV || tr.session.HasHDR
	if tr.stableCopyMode && tr.session.CopyPlan.FMP4 {
		// Each segment is a self-contained fragmented MP4; ServeSegment hands
		// out one shared init.mp4 and the fragments (serveStableCopyFMP4).
		tr.needsFmp4 = false
		tr.segmentExt = ".mp4"
		log.Printf("[hls] session %s: stable copy timeline - video copied into fMP4 segments", tr.session.ID)
	} else if tr.stableCopyMode {
		tr.needsFmp4 = false
		tr.segmentExt = ".ts"
		log.Printf("[hls] session %s: stable copy timeline - video copied into MPEG-TS segments", tr.session.ID)
	} else if tr.stableCastMode {
		tr.needsFmp4 = false
		tr.segmentExt = ".ts"
		log.Printf("[hls] session %s: using MPEG-TS segments for cast compatibility", tr.session.ID)
	} else if tr.session.HasDV && !tr.session.DVDisabled {
		tr.segmentExt = ".m4s"
		if tr.needsVideoTranscode || copiesOtherThanHEVC(tr.session, tr.needsVideoTranscode, tr.videoCodec) {
			log.Printf("[hls] session %s: using fMP4 H.264 output for web-compatible Dolby Vision/HDR source; skipping HEVC DV tag and hevc_metadata filter", tr.session.ID)
		} else {
			// Use correct codec tag based on DV profile:
			// - dvh1: Profile 8 with HDR10-compatible base layer (bl_compat_id=1,2)
			// - dvhe: Profile 5, 7 without HDR10-compatible base layer
			dvTag := "dvh1"
			if strings.HasPrefix(tr.session.DVProfile, "dvhe.05") || strings.HasPrefix(tr.session.DVProfile, "dvhe.07") {
				dvTag = "dvhe"
			}
			// For DV content, -strict unofficial enables FFmpeg to write dvcC/dvvC boxes
			// IMPORTANT: -strict unofficial MUST be placed AFTER -i (as output option, not input option)
			// NOTE: hevc_metadata filter is safe to use with DV - it only modifies VUI color parameters
			// and does NOT interfere with dvcC box generation (tested). This fixes sources with
			// incorrect color metadata (e.g., bt709 instead of bt2020/PQ) which cause saturated colors.
			// Do NOT use dovi_rpu filter as it DOES break dvcC generation.
			tr.args = append(tr.args, "-strict", "unofficial", "-tag:v", dvTag, "-bsf:v", "hevc_metadata=colour_primaries=9:transfer_characteristics=16:matrix_coefficients=9")
			log.Printf("[hls] session %s: using %s tag with fMP4 segments for Dolby Vision (profile: %s)", tr.session.ID, dvTag, tr.session.DVProfile)
		}
	} else if tr.session.HasHDR || (tr.session.HasDV && tr.session.DVDisabled) {
		// Also handles DV fallback - DV Profile 8 has HDR10 base layer that plays fine without DV metadata
		tr.segmentExt = ".m4s"
		if tr.needsVideoTranscode || copiesOtherThanHEVC(tr.session, tr.needsVideoTranscode, tr.videoCodec) {
			log.Printf("[hls] session %s: using fMP4 H.264 output for web-compatible HDR source; skipping hvc1 tag and hevc_metadata filter", tr.session.ID)
		} else if tr.session.HDRMetadataDisabled {
			// Use hevc_metadata to ensure proper BT.2020/PQ color signaling for HDR10 content.
			// Skip hevc_metadata filter if it failed previously (malformed SEI data)
			// Stream will still play, just without explicit HDR color signaling in fMP4
			tr.args = append(tr.args, "-tag:v", "hvc1")
			log.Printf("[hls] session %s: using hvc1 tag with fMP4 segments WITHOUT hevc_metadata filter (disabled due to malformed SEI)", tr.session.ID)
		} else {
			tr.args = append(tr.args, "-tag:v", "hvc1", "-bsf:v", "hevc_metadata=colour_primaries=9:transfer_characteristics=16:matrix_coefficients=9")
			if tr.session.DVDisabled {
				log.Printf("[hls] session %s: using hvc1 tag with fMP4 segments and HDR10 color metadata (DV disabled, using HDR10 base layer)", tr.session.ID)
			} else {
				log.Printf("[hls] session %s: using hvc1 tag with fMP4 segments with HDR10 color metadata", tr.session.ID)
			}
		}
	} else if tr.session.CastMode && !tr.needsVideoTranscode && castPrefersMpegTS(tr.session, tr.m.castCapabilities(tr.session)) {
		// Cast receivers built into TVs (and older Chromecast firmware) reject
		// HLS in fMP4 outright: the load is accepted, segments are fetched, and
		// playback never starts. MPEG-TS is the universally understood Cast
		// container, and H.264 + AAC/AC-3 remux into it without re-encoding, so
		// direct Cast keeps its zero-transcode video path.
		tr.needsFmp4 = false
		tr.segmentExt = ".ts"
		log.Printf("[hls] session %s: using MPEG-TS segments for direct Cast remux (Chromecast fMP4 HLS is not universally supported)", tr.session.ID)
	} else if tr.forceAAC && !tr.session.DirectCastMode {
		// Non-direct Cast sessions (forceAAC=true): use MPEG-TS for maximum
		// Chromecast compatibility. Direct Cast may still normalize audio to AAC
		// while preserving the original video/container path.
		tr.needsFmp4 = false
		tr.segmentExt = ".ts"
		log.Printf("[hls] session %s: using MPEG-TS segments for cast/forceAAC session (Chromecast compatibility)", tr.session.ID)
	} else {
		// TESTING: Use fMP4 for all content (normally SDR uses .ts MPEG-TS segments)
		// This allows testing HLS with react-native-video for SDR content
		// Don't force codec tag - let FFmpeg auto-detect (works for both H.264 and HEVC)
		tr.needsFmp4 = true
		tr.segmentExt = ".m4s"
		log.Printf("[hls] session %s: using fMP4 segments for SDR content (testing, no codec tag forced)", tr.session.ID)
	}

	// Remember what was actually chosen. Everything downstream that needs to name a segment
	// re-derived this from session flags instead, and got it wrong for direct Cast: that path
	// remuxes to MPEG-TS but satisfies none of the fMP4 exclusions, so a completed playlist was
	// rebuilt advertising `.m4s` files that were never written. The receiver then asked for
	// segment0.m4s, got nothing, and stopped. One recorded fact beats six reconstructions.
	tr.session.mu.Lock()
	tr.session.SegmentExt = tr.segmentExt
	tr.session.mu.Unlock()

	// Audio handling
	audioCodecHandled := false

	aacLayout := hlsAACChannelLayoutLabel(tr.session.PlaybackTarget)
	// The audio the receiver actually decodes. Channels are only known when we
	// encode it ourselves; a copied track's channel count is not probed.
	tr.castPlanAudioCodec, tr.castPlanAudioChannels = "", 0
	tr.audioCopied = false

	// Check if a specific incompatible audio track was selected (TrueHD, DTS, etc.)
	if tr.mappedSpecificAudio && tr.session.AudioTrackIndex >= 0 {
		for i := range tr.audioStreams {
			if tr.audioStreams[i].Index == tr.session.AudioTrackIndex {
				needsTranscode := IsIncompatibleAudioCodec(tr.audioStreams[i].Codec) && !tr.session.audioTranscodingDisabled()
				if needsTranscode {

					// Transcode selected incompatible track to AAC.
					// Web: stereo for MSE. Cast: stereo unless receiver allows multichannel.
					// Native: 5.1. Always include aresample for TrueHD/DTS timing.
					log.Printf("[hls] session %s: transcoding selected %s track to AAC (%s)", tr.session.ID, tr.audioStreams[i].Codec, aacLayout)
					caps := tr.m.castCapabilities(tr.session)
					env := sessionCastAudioEnvelope(tr.session, caps)
					tr.args = appendAACTranscodeArgs(tr.args, "", env, tr.session.PlaybackTarget, tr.session.TranscodingOffset, applyWebSeekPTSFilters)
					tr.castPlanAudioCodec, tr.castPlanAudioChannels = "aac", castAACChannels(env)
					audioCodecHandled = true
				}
				break
			}
		}
	}

	if !audioCodecHandled {
		if tr.forceAAC {

			// Transcode first audio to AAC, copy others when not Cast.
			// Channel layout: web stereo, cast capability-aware, else 5.1.
			log.Printf("[hls] session %s: forceAAC transcoding primary audio to AAC (%s)", tr.session.ID, aacLayout)
			caps := tr.m.castCapabilities(tr.session)
			env := sessionCastAudioEnvelope(tr.session, caps)
			tr.args = appendAACTranscodeArgs(tr.args, ":0", env, tr.session.PlaybackTarget, tr.session.TranscodingOffset, applyWebSeekPTSFilters)
			tr.castPlanAudioCodec, tr.castPlanAudioChannels = "aac", castAACChannels(env)
			if !tr.session.CastMode {
				tr.args = append(tr.args, "-c:a:1", "copy")
			}
		} else if tr.hasTrueHD && !tr.hasCompatibleAudio && !tr.session.audioTranscodingDisabled() {
			// If only TrueHD exists, we must transcode it.
			log.Printf("[hls] session %s: transcoding TrueHD to AAC (no compatible alternative, %s)", tr.session.ID, aacLayout)
			caps := tr.m.castCapabilities(tr.session)
			env := sessionCastAudioEnvelope(tr.session, caps)
			tr.args = appendAACTranscodeArgs(tr.args, "", env, tr.session.PlaybackTarget, tr.session.TranscodingOffset, applyWebSeekPTSFilters)
			tr.castPlanAudioCodec, tr.castPlanAudioChannels = "aac", castAACChannels(env)
		} else if applyWebSeekPTSFilters && !tr.session.audioTranscodingDisabled() {
			// Compatible audio still needs asetpts after mid-file input seek so A/V clocks match.
			log.Printf("[hls] session %s: re-encoding compatible audio to AAC for web seek timeline reset", tr.session.ID)
			caps := tr.m.castCapabilities(tr.session)
			env := sessionCastAudioEnvelope(tr.session, caps)
			tr.args = appendAACTranscodeArgs(tr.args, "", env, tr.session.PlaybackTarget, tr.session.TranscodingOffset, applyWebSeekPTSFilters)
			tr.castPlanAudioCodec, tr.castPlanAudioChannels = "aac", castAACChannels(env)
		} else {
			// Copy compatible audio
			tr.args = append(tr.args, "-c:a", "copy")
			tr.audioCopied = true
			if selected, ok := selectedAudioStream(tr.audioStreams, tr.session.AudioTrackIndex); ok {
				tr.castPlanAudioCodec = selected.Codec
			}
			if fmp4AACCopyNeedsADTSConversion(tr.needsFmp4, tr.castPlanAudioCodec, tr.directInputPath, tr.session.Path) {
				// MPEG-TS carries AAC as ADTS; the fMP4 muxer refuses it
				// ("Malformed AAC bitstream") unless converted to raw AAC.
				tr.args = append(tr.args, "-bsf:a", "aac_adtstoasc")
				log.Printf("[hls] session %s: converting copied ADTS AAC from MPEG-TS for fMP4 segments", tr.session.ID)
			}
		}
	}
}
