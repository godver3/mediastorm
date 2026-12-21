package handlers

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"novastream/internal/netproxy"
)

// probeLiveQualityViaProxy runs the quality check with the upstream fetched by the proxied Go
// client, as playback does: HLS through a local relay, anything else piped into ffprobe's stdin.
func (h *VideoHandler) probeLiveQualityViaProxy(ctx context.Context, streamURL, proxy string, headers map[string]string, hlsInput bool) (liveQualityResult, error) {
	base := []string{"-v", "error", "-probesize", "5000000", "-analyzeduration", "5000000",
		"-print_format", "json", "-show_streams", "-show_format"}
	if hlsInput {
		relay, err := startLiveHLSInputRelay(ctx, streamURL, proxy, headers)
		if err != nil {
			return liveQualityResult{}, err
		}
		defer relay.Close()
		// The relay serves every resource under a .m3u8 path, so segment extension checks
		// must be relaxed exactly as for live playback.
		args := append(base, "-rw_timeout", "10000000", "-protocol_whitelist", "http,tcp,crypto")
		args = append(args, supportedHLSDemuxerArgs(h.ffprobePath, "-allowed_extensions", "ALL",
			"-allowed_segment_extensions", "ALL", "-extension_picky", "0")...)
		args = append(args, "-i", relay.URL)
		return h.runLiveQualityProbe(ctx, args, nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return liveQualityResult{}, err
	}
	req.Header.Set("User-Agent", liveStreamUserAgent)
	applyRequestHeaders(req.Header, headers)
	client, err := netproxy.NewHTTPClientWithOptions(netproxy.HTTPClientOptions{ResponseHeaderTimeout: 15 * time.Second}, proxy)
	if err != nil {
		return liveQualityResult{}, err
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return liveQualityResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return liveQualityResult{}, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	args := append(base, "-protocol_whitelist", "pipe", "-i", "pipe:0")
	return h.runLiveQualityProbe(ctx, args, resp.Body)
}
