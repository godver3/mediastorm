package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"novastream/models"
)

// SetIndexerUserAgentLookup supplies per-indexer User-Agent overrides for
// NZB fetches made by track probing. Call before ConfigureTrackProbing.
func (h *UsenetHandler) SetIndexerUserAgentLookup(fn func(indexer string) string) {
	h.userAgentFor = fn
	if h.trackProber != nil {
		h.trackProber.userAgentFor = fn
	}
}

// SetIndexerStealthProxyLookup supplies per-indexer stealth proxy URLs for
// NZB fetches made by track probing. Call before ConfigureTrackProbing.
func (h *UsenetHandler) SetIndexerStealthProxyLookup(fn func(indexer string) string) {
	h.stealthProxyFor = fn
	if h.trackProber != nil {
		h.trackProber.stealthProxyFor = fn
	}
}

// ConfigureTrackProbing enables optional audio/subtitle track probing via WebDAV + ffprobe.
// When configured the handler probes tracks whenever probeForTracks=true arrives in the request.
// Requires all four parameters to be non-empty; silently skips configuration otherwise.
func (h *UsenetHandler) ConfigureTrackProbing(importer nzbImporter, metadata usenetProbeMetadataService, externalResolver externalUsenetTrackResolver, ffprobePath, baseURL, prefix, username, password string) {
	if importer == nil || ffprobePath == "" || baseURL == "" || prefix == "" {
		return
	}
	// Build base URL with embedded credentials, mirroring ConfigureLocalWebDAVAccess in video.go.
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		log.Printf("[usenet-tracks] invalid WebDAV base URL %q: %v", baseURL, err)
		return
	}
	if username != "" {
		parsed.User = url.UserPassword(username, password)
	}
	parsed.Path = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""

	h.trackProber = &usenetTrackProber{
		importer:         importer,
		metadata:         metadata,
		externalResolver: externalResolver,
		httpClient:       &http.Client{Timeout: 60 * time.Second},
		ffprobePath:      ffprobePath,
		webdavBase:       strings.TrimRight(parsed.String(), "/"),
		webdavPrefix:     "/" + strings.Trim(prefix, "/"),
		userAgentFor:     h.userAgentFor,
		stealthProxyFor:  h.stealthProxyFor,
	}
	log.Printf("[usenet-tracks] track probing configured via WebDAV")
}

// CheckHealth accepts an NZB indexer result and returns segment availability from Usenet.
// When probeForTracks=true in the request body, also probes audio/subtitle tracks via WebDAV+ffprobe.
func (h *UsenetHandler) CheckHealth(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Result         models.NZBResult `json:"result"`
		ProbeForTracks bool             `json:"probeForTracks,omitempty"`
		ProfileID      string           `json:"profileId,omitempty"`
	}

	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&request); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if request.ProfileID != "" {
		if request.Result.Attributes == nil {
			request.Result.Attributes = map[string]string{}
		}
		request.Result.Attributes["profileId"] = request.ProfileID
	}

	res, err := h.Service.CheckHealth(r.Context(), request.Result)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if h.healthMemory != nil && res != nil {
		h.healthMemory.RecordUsenetHealth(request.Result, res)
	}

	// Probe for tracks when requested and the file is healthy.
	if request.ProbeForTracks && res != nil && res.Healthy {
		res.TracksProbed = true
		if h.trackProber != nil {
			audio, subs, probeErr := h.trackProber.probe(r.Context(), request.Result)
			if probeErr != "" {
				log.Printf("[usenet-tracks] probe failed for %q: %s", request.Result.Title, probeErr)
				res.TrackProbeError = probeErr
			} else {
				res.AudioTracks = audio
				res.SubtitleTracks = subs
			}
		} else {
			res.TrackProbeError = "track probing not configured (requires WebDAV and ffprobe)"
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}
