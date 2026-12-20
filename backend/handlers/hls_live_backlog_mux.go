package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"

	"novastream/internal/requestsecurity"
)

// prefetchLiveBacklog makes the backlog segments after n in the background.
func (m *HLSManager) prefetchLiveBacklog(session *HLSSession, n int) {
	end := session.liveBacklogEnd()
	for next := n + 1; next <= n+liveBacklogPrefetch && next < end; next++ {
		go func(next int) {
			err := m.ensureLiveBacklogSegment(context.Background(), session, next, true)
			if err != nil && !errors.Is(err, errLiveBacklogGone) && !errors.Is(err, errLiveBacklogStale) && !errors.Is(err, errLiveBacklogStopped) {
				log.Printf("[hls] live session %s: %s", session.ID, requestsecurity.TextForLog(err.Error()))
			}
		}(next)
	}
}

// liveBacklogMuxArgs mux one source segment (and its separate audio segment) into an MPEG-TS
// segment keeping the source timestamps, with the audio stream the live encode takes.
func liveBacklogMuxArgs(videoURL, audioURL string, headers map[string]string, audio liveBacklogAudio, output string) []string {
	return liveBacklogMuxArgsFor(videoURL, liveBacklogAudioInput{URL: audioURL}, headers, videoURL, audio, output)
}

// liveBacklogAudioInput is a backlog segment's separate audio: a URL, or a local file of packed
// audio with its ID3 timestamp as Offset (seconds) and its demuxer as Format (packedAudioFormat).
type liveBacklogAudioInput struct {
	URL    string // "" when the video segment carries the audio
	File   bool
	Offset float64
	Format string
}

func liveBacklogMuxArgsFor(videoURL string, audioIn liveBacklogAudioInput, headers map[string]string, channelURL string, audio liveBacklogAudio, output string) []string {
	input := func(uri string) []string {
		// Input options apply to the next -i only.
		args := []string{"-protocol_whitelist", liveBacklogProtocols, "-rw_timeout", liveBacklogReadTimeout, "-user_agent", liveStreamUserAgent}
		if h := ffmpegHeadersArg(liveHeadersFor(headers, channelURL, uri)); h != "" {
			args = append(args, "-headers", h)
		}
		return append(args, "-i", uri)
	}
	args := []string{"-nostdin", "-y", "-loglevel", "error"}
	args = append(args, input(videoURL)...)
	audioInput := "0"
	switch {
	case audioIn.File:
		// Packed audio starts at 0 for FFmpeg's raw demuxers: its ID3 timestamp moves it onto the
		// video's timeline (-copyts keeps both).
		args = append(args, "-protocol_whitelist", "file", "-itsoffset", strconv.FormatFloat(audioIn.Offset, 'f', 6, 64))
		if audioIn.Format != "" {
			args = append(args, "-f", audioIn.Format)
		}
		args = append(args, "-i", audioIn.URL)
		audioInput = "1"
	case audioIn.URL != "":
		args = append(args, input(audioIn.URL)...)
		audioInput = "1"
	}
	if audio.stream != liveBacklogAutoAudio {
		args = append(args, "-map", "0:v:0?") // radio channels have none
		if audio.stream >= 0 {
			args = append(args, "-map", fmt.Sprintf("%s:a:%d", audioInput, audio.stream))
		}
	}
	// -copyinkf keeps the frames before a segment's first keyframe (sources cut by time).
	args = append(args, "-sn", "-dn", "-c:v", "copy", "-copyinkf")
	if audio.copy {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, timeshiftAudioArgs...)
	}
	return append(args, "-copyts", "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", output)
}
