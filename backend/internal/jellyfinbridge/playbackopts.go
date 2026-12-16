package jellyfinbridge

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"novastream/services/playback"
)

// applyPlaybackInfoQuery reads the PlaybackInfo options a client may pass in
// the query string instead of (or besides) the body. As on the server, the
// query wins; MaxStreamingBitrate is the lower of the two.
func applyPlaybackInfoQuery(r *http.Request, req *playbackInfoRequest) {
	boolQuery := func(name string, dst **bool) {
		if v := queryValue(r, name); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				*dst = &b
			}
		}
	}
	boolQuery("EnableDirectPlay", &req.EnableDirectPlay)
	boolQuery("EnableDirectStream", &req.EnableDirectStream)
	boolQuery("EnableTranscoding", &req.EnableTranscoding)
	boolQuery("AllowVideoStreamCopy", &req.AllowVideoCopy)
	boolQuery("AllowAudioStreamCopy", &req.AllowAudioCopy)
	boolQuery("IsPlayback", &req.IsPlayback)
	if v := queryValue(r, "MaxStreamingBitrate"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 && (req.MaxStreamingBitrate == nil || *req.MaxStreamingBitrate <= 0 || n < *req.MaxStreamingBitrate) {
			req.MaxStreamingBitrate = &n
		}
	}
}

// ignoreCopyFallback drops the stream copy restrictions of a client retrying
// after a failure that was the source's or the bridge's doing (a release
// switch), not the copy's.
func (req *playbackInfoRequest) ignoreCopyFallback() {
	req.AllowVideoCopy, req.AllowAudioCopy = nil, nil
}

// dropQuotedSubtitleOff ignores a SubtitleStreamIndex of "-1" sent as a
// string. Only jellyfin-web's item details page sends the index that way:
// its subtitle select's value, "-1" ("Off") whenever the item's media
// sources list no subtitle tracks to pick from, which the bridge's never do
// (the tracks are known once a release is resolved). That is no pick and
// must not turn off the subtitles mediastorm or the series' track memory
// chose. The player's own menu sends numbers.
func (req *playbackInfoRequest) dropQuotedSubtitleOff() {
	if req.subtitleQuoted && req.SubtitleStreamIndex != nil && *req.SubtitleStreamIndex == -1 {
		req.SubtitleStreamIndex = nil
	}
}

// informational reports whether a PlaybackInfo only asks what would play
// (IsPlayback=false): it must not start resolving a release, which costs
// indexer, debrid and usenet requests. Without IsPlayback (also on GET,
// which some clients use to play) it is a playback request, as before.
func (req playbackInfoRequest) informational() bool {
	return req.IsPlayback != nil && !*req.IsPlayback
}

// bitrateLimit is the lowest of the request's and the profile's
// MaxStreamingBitrate (0: none).
func (req playbackInfoRequest) bitrateLimit(profile *clientProfile) int64 {
	limit := int64(0)
	if req.MaxStreamingBitrate != nil && *req.MaxStreamingBitrate > 0 {
		limit = *req.MaxStreamingBitrate
	}
	if n := profile.maxStreamingBitrate(); n > 0 && (limit == 0 || n < limit) {
		limit = n
	}
	return limit
}

// sourceBitrate is the stream's overall bitrate in bit/s (0: unknown).
func sourceBitrate(status *playback.PrequeueStatusResponse, probe *mediaProbe) int64 {
	if probe != nil && probe.FormatBitRate > 0 {
		return probe.FormatBitRate
	}
	duration := 0.0
	if status != nil {
		duration = status.Duration
	}
	if duration <= 0 && probe != nil {
		duration = probe.DurationSeconds
	}
	if status != nil && status.FileSize > 0 && duration > 0 {
		return int64(float64(status.FileSize) * 8 / duration)
	}
	return 0
}

// unknownSourceBitrate is what a source of unknown bitrate counts as for a
// bitrate limit (Jellyfin's default for a missing MaxStreamingBitrate).
const unknownSourceBitrate = 40_000_000

// limitedBitrate is the source's bitrate as compared to a client's limit:
// unknown counts as unknownSourceBitrate, so a low limit is not ignored.
func limitedBitrate(status *playback.PrequeueStatusResponse, probe *mediaProbe) int64 {
	if bitrate := sourceBitrate(status, probe); bitrate > 0 {
		return bitrate
	}
	return unknownSourceBitrate
}

// hlsOptions are the per-URL settings of an HLS TranscodingUrl, as Jellyfin
// writes them into it: the client's fallback after a failed copy (stream copy
// disallowed), the reasons the source cannot play directly, and the bitrate
// limit. jellyfin-web reads the copy markers to decide how to retry.
type hlsOptions struct {
	noVideoCopy bool
	noAudioCopy bool
	maxBitrate  int64
	reasons     []string
	burn        int // stream index of a picture subtitle to draw into the video, 0: none
	cues        int // stream index of a text subtitle to write the cues of, 0: none
	// repeatConfig: every segment gets the H.264 parameter sets.
	repeatConfig bool
}

// encode adds the options to a TranscodingUrl query.
func (o hlsOptions) encode(q url.Values) {
	if o.noVideoCopy {
		q.Set("AllowVideoStreamCopy", "false")
	}
	if o.noAudioCopy {
		q.Set("AllowAudioStreamCopy", "false")
	}
	if o.maxBitrate > 0 {
		q.Set("MaxStreamingBitrate", strconv.FormatInt(o.maxBitrate, 10))
	}
	if len(o.reasons) > 0 {
		q.Set("TranscodeReasons", strings.Join(o.reasons, ","))
	}
}

// hlsOptionsFrom reads the client's options from a master playlist request:
// the copy markers and the bitrate limit. The URL's
// TranscodeReasons are not read back: they describe the release the URL was
// handed out for, which an in-place switch may have replaced since;
// ensureVODHLS works out the copy restrictions for the current one.
func hlsOptionsFrom(r *http.Request) hlsOptions {
	var o hlsOptions
	o.noVideoCopy = strings.EqualFold(queryValue(r, "AllowVideoStreamCopy"), "false")
	o.noAudioCopy = strings.EqualFold(queryValue(r, "AllowAudioStreamCopy"), "false")
	if n, err := strconv.ParseInt(queryValue(r, "MaxStreamingBitrate"), 10, 64); err == nil && n > 0 {
		o.maxBitrate = n
	}
	if n := parseIntDefault(queryValue(r, "BurnSubtitle"), 0); n > 0 {
		o.burn, o.noVideoCopy = n, true
	}
	o.cues = max(parseIntDefault(queryValue(r, "TextSubtitle"), 0), 0)
	o.repeatConfig = strings.EqualFold(queryValue(r, "RepeatConfig"), "true")
	return o
}

// bitrateSteps are the bitrate limits encodes are made for. A client's limit
// is rounded down to one: jellyfin-web's automatic quality sends whatever it
// measured, and each distinct value would start its own encode.
var bitrateSteps = []int64{
	400_000, 720_000, 1_500_000, 2_000_000, 3_000_000, 4_000_000, 6_000_000, 8_000_000, 10_000_000,
	12_000_000, 15_000_000, 20_000_000, 25_000_000, 30_000_000, 40_000_000, 50_000_000, 60_000_000,
	80_000_000, 100_000_000, 120_000_000,
}

// bitrateStep rounds a bitrate limit down to a step (one below the lowest
// stays as it is).
func bitrateStep(limit int64) int64 {
	step := limit
	for _, s := range bitrateSteps {
		if s > limit {
			break
		}
		step = s
	}
	return step
}

// key tells HLS sessions of one play session apart: a retry without stream
// copy must not get the copy session it is falling back from.
func (o hlsOptions) key(audio int) string {
	key := fmt.Sprintf("a%d", audio)
	if o.noVideoCopy {
		key += "-nv"
	}
	if o.noAudioCopy {
		key += "-na"
	}
	if o.maxBitrate > 0 {
		key += "-b" + strconv.FormatInt(bitrateStep(o.maxBitrate), 10)
	}
	if o.burn > 0 {
		key += "-s" + strconv.Itoa(o.burn)
	}
	if o.cues > 0 {
		key += "-t" + strconv.Itoa(o.cues)
	}
	if o.repeatConfig {
		key += "-r"
	}
	return key
}

// videoBitrateCap is the video bitrate an encode for the limit may use: the
// limit minus room for the (AAC) audio.
func videoBitrateCap(limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	return max(limit-256_000, 400_000)
}

// copyLimits adds what keeps the HLS stream of the release sess plays now
// from copying: the codec profiles of the DeviceProfile the client sent with
// PlaybackInfo, and a source above the bitrate limit. It is worked out here,
// when the stream starts, for the release the session plays at that moment.
func (s *Server) copyLimits(ctx context.Context, p *principal, sess *playSession, status *playback.PrequeueStatusResponse, audio int, opts hlsOptions) hlsOptions {
	sess.mu.Lock()
	raw := sess.profile
	sess.mu.Unlock()
	if len(raw) == 0 {
		// A stream opened without PlaybackInfo: the profile the client
		// reported with its capabilities.
		raw = s.capabilities.deviceProfile(capabilityKey(p))
	}
	profile := parseClientProfile(raw)
	if profile == nil && opts.maxBitrate <= 0 {
		return opts
	}
	probe := s.probeMedia(ctx, p, sess, status)
	if opts.maxBitrate > 0 && limitedBitrate(status, probe) > opts.maxBitrate {
		opts.noVideoCopy = true
	}
	if profile == nil {
		return opts
	}
	streams := mediaStreamsFromStatus(status)
	applyProbe(streams, probe)
	facts := factsFromStreams(streams, "", audio)
	facts.estimateVideoBitrate(streams, sourceBitrate(status, probe))
	video, audioReasons := profile.copyReasons(facts)
	if len(video) > 0 || len(audioReasons) > 0 {
		log.Printf("[jellyfin-bridge] HLS for %s: no copy of the video for %v, of the audio for %v", sess.ItemID, video, audioReasons)
	}
	opts.noVideoCopy = opts.noVideoCopy || len(video) > 0
	opts.noAudioCopy = opts.noAudioCopy || len(audioReasons) > 0
	return opts
}
