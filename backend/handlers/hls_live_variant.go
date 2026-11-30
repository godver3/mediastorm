package handlers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"novastream/internal/netproxy"
)

// liveHLSMasterLimit bounds how much of an upstream playlist is read while choosing a variant.
const liveHLSMasterLimit = 1 << 20

// liveHLSPick is what FFmpeg should read instead of a live channel's master playlist: one muxed
// variant (Variant), or, when the variants take their audio from renditions, a master trimmed to
// one variant and its default audio rendition (Master, the playlist text with absolute URIs).
type liveHLSPick struct {
	Variant string
	Master  string
}

func (p liveHLSPick) found() bool { return p.Variant != "" || p.Master != "" }

// resolveLiveHLSVariant returns what FFmpeg should read for a live HLS source whose URL answers
// with a master playlist, or nothing to keep reading the URL as before; reason then says why, for
// the log (it never carries the URL, whose query holds the provider's session token).
//
// Given a master playlist, FFmpeg's default stream selection takes video from the highest
// resolution variant and audio from whichever variant ranks first, often a different one, plus any
// WebVTT rendition, and it opens every variant's playlist. On Pluto TV (and stitched-ad FAST
// channels in general) those are separate live playlists that splice ads in independently: at an ad
// break their timestamps jump at different moments, new streams appear, the HLS demuxer's
// cross-playlist interleaving stalls, and the session stops producing segments. One muxed variant
// keeps audio and video on a single timeline. A master whose variants take their audio from
// renditions (Pluto's US channels) cannot be read as one playlist; it is trimmed to the variant and
// its one audio rendition, which splice their ads in step. Either is also the bandwidth of one
// rendition instead of several.
//
// Redirects are followed and URIs are resolved against the final URL, which also spares
// redirectors such as pluto-for-channels a second tune (each /watch request starts a new Pluto
// session). A request that fails outright or answers 5xx/429 is tried once more: falling back to
// the master is what freezes the channel at an ad break, so a transient error is worth a second
// request.
func resolveLiveHLSVariant(ctx context.Context, rawURL string, headers map[string]string) (pick liveHLSPick, reason string) {
	client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{ResponseHeaderTimeout: 15 * time.Second}, "")
	if err != nil {
		return liveHLSPick{}, "client: " + err.Error()
	}
	defer client.CloseIdleConnections()
	for attempt := 1; ; attempt++ {
		body, finalURL, reason, retry := fetchLiveHLSMaster(ctx, client, rawURL, headers)
		if reason == "" {
			return pickLiveHLSVariant(body, finalURL)
		}
		if !retry || attempt >= liveHLSVariantAttempts || ctx.Err() != nil {
			return liveHLSPick{}, reason
		}
		select {
		case <-ctx.Done():
			return liveHLSPick{}, reason
		case <-time.After(liveHLSVariantRetryDelay):
		}
	}
}

const (
	liveHLSVariantAttempts   = 2
	liveHLSVariantRetryDelay = 500 * time.Millisecond
)

// fetchLiveHLSMaster reads the channel URL. On failure reason is set (without the URL) and retry
// says whether another request might succeed.
func fetchLiveHLSMaster(ctx context.Context, client *http.Client, rawURL string, headers map[string]string) (body string, finalURL *url.URL, reason string, retry bool) {
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, "bad URL", false
	}
	req.Header.Set("User-Agent", liveStreamUserAgent)
	applyRequestHeaders(req.Header, headers)
	resp, err := client.Do(req)
	if err != nil {
		// *url.Error repeats the URL (and its token); keep only the cause.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return "", nil, "request failed: " + err.Error(), true
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		retry := resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests
		return "", nil, "status " + strconv.Itoa(resp.StatusCode), retry
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, liveHLSMasterLimit))
	if err != nil {
		return "", nil, "read failed: " + err.Error(), true
	}
	return string(data), resp.Request.URL, "", false
}

// pickLiveHLSVariant chooses the highest-bandwidth variant of a master playlist, resolved against
// base: the variant itself when it carries its audio, else a master trimmed to it and the default
// rendition (else the first) of its audio group. It returns nothing and the reason for a media
// playlist or for anything it cannot parse.
func pickLiveHLSVariant(playlist string, base *url.URL) (pick liveHLSPick, reason string) {
	scanner := bufio.NewScanner(strings.NewReader(playlist))
	scanner.Buffer(make([]byte, 0, 64*1024), liveHLSMasterLimit)
	type audioRendition struct {
		line, uri string
		isDefault bool
	}
	audioGroups := map[string][]audioRendition{}
	first := true
	var (
		pending              string // the #EXT-X-STREAM-INF line awaiting its URI
		pendingBW            int64
		bestBW               int64 = -1
		bestURI, bestInf     string
		version, independent string
		sawVariant           bool
	)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if first {
			// A UTF-8 byte order mark is not part of the tag.
			line = strings.TrimPrefix(line, "\ufeff")
			if !strings.HasPrefix(line, "#EXTM3U") {
				return liveHLSPick{}, fmt.Sprintf(liveHLSReasonNotPlaylist+" (starts %q)", liveHLSPreview(line))
			}
			first = false
			continue
		}
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-VERSION:"):
			version = line
		case line == "#EXT-X-INDEPENDENT-SEGMENTS":
			independent = line
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if strings.EqualFold(attrs["TYPE"], "AUDIO") {
				group := attrs["GROUP-ID"]
				audioGroups[group] = append(audioGroups[group], audioRendition{
					line: line, uri: strings.TrimSpace(attrs["URI"]), isDefault: strings.EqualFold(attrs["DEFAULT"], "YES"),
				})
			}
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			pendingBW, _ = strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)
			pending, sawVariant = line, true
		case strings.HasPrefix(line, "#"):
		case pending != "":
			if pendingBW > bestBW {
				bestBW, bestURI, bestInf = pendingBW, line, pending
			}
			pending = ""
		}
	}
	if err := scanner.Err(); err != nil {
		return liveHLSPick{}, "parse: " + err.Error()
	}
	if first {
		return liveHLSPick{}, "empty response"
	}
	if !sawVariant {
		return liveHLSPick{}, liveHLSReasonMediaPlaylist
	}
	if bestURI == "" {
		return liveHLSPick{}, "no variant URI"
	}
	variant, reason := resolveLiveHLSPlaylistURI(base, bestURI)
	if reason != "" {
		return liveHLSPick{}, "variant " + reason
	}
	group := strings.TrimSpace(parseHLSAttributes(strings.TrimPrefix(bestInf, "#EXT-X-STREAM-INF:"))["AUDIO"])
	if group == "" {
		return liveHLSPick{Variant: variant}, ""
	}
	renditions := audioGroups[group]
	if len(renditions) == 0 {
		return liveHLSPick{}, "the variant's AUDIO group is not in the master"
	}
	chosen := 0
	for i, rendition := range renditions {
		if rendition.isDefault && !renditions[chosen].isDefault {
			chosen = i
		}
	}
	if renditions[chosen].uri == "" {
		// A rendition without a URI is the variant's own muxed audio.
		return liveHLSPick{Variant: variant}, ""
	}
	audio, reason := resolveLiveHLSPlaylistURI(base, renditions[chosen].uri)
	if reason != "" {
		return liveHLSPick{}, "audio rendition " + reason
	}
	var master strings.Builder
	master.WriteString("#EXTM3U\n")
	for _, tag := range []string{version, independent} {
		if tag != "" {
			master.WriteString(tag + "\n")
		}
	}
	master.WriteString(liveHLSURIAttribute.ReplaceAllLiteralString(renditions[chosen].line, `URI="`+audio+`"`) + "\n")
	// Subtitle and caption renditions stay out: FFmpeg would only open (or refuse) more playlists.
	attrs := liveHLSRenditionRefs.ReplaceAllString(","+strings.TrimPrefix(bestInf, "#EXT-X-STREAM-INF:"), "")
	master.WriteString("#EXT-X-STREAM-INF:" + strings.TrimPrefix(attrs, ",") + "\n")
	master.WriteString(variant + "\n")
	return liveHLSPick{Master: master.String()}, ""
}

var (
	liveHLSURIAttribute  = regexp.MustCompile(`URI="[^"]*"`)
	liveHLSRenditionRefs = regexp.MustCompile(`,(?:SUBTITLES|CLOSED-CAPTIONS)=(?:"[^"]*"|[^,]*)`)
)

// resolveLiveHLSPlaylistURI resolves a playlist URI of the master against base; reason says why it
// cannot be read.
func resolveLiveHLSPlaylistURI(base *url.URL, uri string) (resolved, reason string) {
	ref, err := url.Parse(uri)
	if err != nil {
		return "", "URI is unparsable"
	}
	if base != nil {
		ref = base.ResolveReference(ref)
	}
	if scheme := strings.ToLower(ref.Scheme); scheme != "http" && scheme != "https" {
		return "", "URI is not http(s)"
	}
	return ref.String(), ""
}

// liveHLSSegmentFormatOptions are the options FFmpeg's HLS demuxer passes to its segment (MPEG-TS)
// demuxer: keep the streams when a segment's PMT moves them to new PIDs (merge_pmt_versions).
const liveHLSSegmentFormatOptions = "merge_pmt_versions=1"

// Reasons pickLiveHLSVariant gives for an input that is certainly not a master playlist.
const (
	liveHLSReasonMediaPlaylist = "already a media playlist"
	liveHLSReasonNotPlaylist   = "not an HLS playlist"
)

// liveHLSMaybeMaster reports whether FFmpeg, reading the channel URL after resolveLiveHLSVariant
// declined for reason, may be reading a master playlist: anything but a media playlist or a
// non-playlist answer, including a request that failed (FFmpeg's own request then decides).
func liveHLSMaybeMaster(reason string) bool {
	return reason != liveHLSReasonMediaPlaylist && !strings.HasPrefix(reason, liveHLSReasonNotPlaylist)
}

// liveHLSPreview is the first few characters of a response, for a log line.
func liveHLSPreview(line string) string {
	const max = 24
	if len(line) > max {
		return line[:max]
	}
	return line
}

// parseHLSAttributes splits an HLS attribute list (KEY=value,KEY="quoted, value").
func parseHLSAttributes(list string) map[string]string {
	attrs := map[string]string{}
	for len(list) > 0 {
		eq := strings.IndexByte(list, '=')
		if eq < 0 {
			break
		}
		key := strings.ToUpper(strings.TrimSpace(list[:eq]))
		list = list[eq+1:]
		var value string
		if strings.HasPrefix(list, "\"") {
			end := strings.IndexByte(list[1:], '"')
			if end < 0 {
				value, list = list[1:], ""
			} else {
				value, list = list[1:1+end], list[2+end:]
			}
			if comma := strings.IndexByte(list, ','); comma >= 0 {
				list = list[comma+1:]
			} else {
				list = ""
			}
		} else if comma := strings.IndexByte(list, ','); comma >= 0 {
			value, list = list[:comma], list[comma+1:]
		} else {
			value, list = list, ""
		}
		attrs[key] = value
	}
	return attrs
}
