package handlers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/internal/netproxy"
)

// liveHLSMasterLimit bounds how much of an upstream playlist is read while choosing a variant.
const liveHLSMasterLimit = 1 << 20

// resolveLiveHLSVariant returns the single media playlist FFmpeg should read for a live HLS source
// whose URL answers with a master playlist, or "" to keep reading the URL as before; reason then
// says why, for the log (it never carries the URL, whose query holds the provider's session token).
//
// Given a master playlist, FFmpeg's default stream selection takes video from the highest
// resolution variant and audio from whichever variant ranks first, often a different one, plus any
// WebVTT rendition. On Pluto TV (and stitched-ad FAST channels in general) those are three separate
// live playlists that splice ads in independently: at the first ad break their timestamps jump at
// different moments, the HLS demuxer's cross-playlist interleaving stalls, and the session stops
// producing segments for good. One muxed variant keeps audio and video on a single timeline. It is
// also the bandwidth of one rendition instead of two or three.
//
// Only masters whose variants carry their own audio qualify: a variant that names an AUDIO group
// needs the master's renditions, so the master is kept. Redirects are followed and the variant is
// resolved against the final URL, which also spares redirectors such as pluto-for-channels a second
// tune (each /watch request starts a new Pluto session). A request that fails outright or answers
// 5xx/429 is tried once more: falling back to the master is what freezes the channel at its first
// ad break, so a transient error is worth a second request.
func resolveLiveHLSVariant(ctx context.Context, rawURL string, headers map[string]string) (variant, reason string) {
	client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{ResponseHeaderTimeout: 15 * time.Second}, "")
	if err != nil {
		return "", "client: " + err.Error()
	}
	defer client.CloseIdleConnections()
	for attempt := 1; ; attempt++ {
		body, finalURL, reason, retry := fetchLiveHLSMaster(ctx, client, rawURL, headers)
		if reason == "" {
			return pickLiveHLSVariant(body, finalURL)
		}
		if !retry || attempt >= liveHLSVariantAttempts || ctx.Err() != nil {
			return "", reason
		}
		select {
		case <-ctx.Done():
			return "", reason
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
// base. It returns "" and the reason for a media playlist, for a master whose variants use separate
// audio renditions, or for anything it cannot parse.
func pickLiveHLSVariant(playlist string, base *url.URL) (variant, reason string) {
	scanner := bufio.NewScanner(strings.NewReader(playlist))
	scanner.Buffer(make([]byte, 0, 64*1024), liveHLSMasterLimit)
	first := true
	var (
		pending    bool
		pendingBW  int64
		bestBW     int64 = -1
		bestURI    string
		sawVariant bool
	)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if first {
			// A UTF-8 byte order mark is not part of the tag.
			line = strings.TrimPrefix(line, "\ufeff")
			if !strings.HasPrefix(line, "#EXTM3U") {
				return "", fmt.Sprintf(liveHLSReasonNotPlaylist+" (starts %q)", liveHLSPreview(line))
			}
			first = false
			continue
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			attrs := parseHLSAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			if strings.TrimSpace(attrs["AUDIO"]) != "" {
				return "", "variants use separate AUDIO renditions"
			}
			bandwidth, _ := strconv.ParseInt(attrs["BANDWIDTH"], 10, 64)
			pending, pendingBW, sawVariant = true, bandwidth, true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if pending {
			if pendingBW > bestBW {
				bestBW, bestURI = pendingBW, line
			}
			pending = false
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "parse: " + err.Error()
	}
	if first {
		return "", "empty response"
	}
	if !sawVariant {
		return "", liveHLSReasonMediaPlaylist
	}
	if bestURI == "" {
		return "", "no variant URI"
	}
	ref, err := url.Parse(bestURI)
	if err != nil {
		return "", "unparsable variant URI"
	}
	resolved := ref
	if base != nil {
		resolved = base.ResolveReference(ref)
	}
	if scheme := strings.ToLower(resolved.Scheme); scheme != "http" && scheme != "https" {
		return "", "variant URI is not http(s)"
	}
	return resolved.String(), ""
}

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
