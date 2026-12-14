package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"path"
	"strings"
	"time"

	"novastream/internal/mediaresolve"
	"novastream/internal/streamheaders"
	"novastream/internal/torboxrate"
)

// extractInfoHashFromMagnet extracts the info hash from a magnet URI.
func extractInfoHashFromMagnet(magnetURL string) string {
	// magnet:?xt=urn:btih:HASH...
	lower := strings.ToLower(magnetURL)
	xtIndex := strings.Index(lower, "xt=urn:btih:")
	if xtIndex == -1 {
		return ""
	}

	hashStart := xtIndex + len("xt=urn:btih:")
	remaining := magnetURL[hashStart:]

	// Hash ends at & or end of string
	ampIndex := strings.Index(remaining, "&")
	if ampIndex == -1 {
		return strings.ToLower(strings.TrimSpace(remaining))
	}

	return strings.ToLower(strings.TrimSpace(remaining[:ampIndex]))
}

var mediaExtensionPriority = map[string]int{
	".mp4":  0,
	".m4v":  1,
	".mkv":  2,
	".webm": 3,
	".mov":  4,
	".avi":  5,
	".mpg":  6,
	".mpeg": 6,
	".ts":   7,
	".m2ts": 7,
	".mts":  7,
	".wmv":  8,
	".flv":  9,
	".vob":  10,
	".ogv":  11,
	".3gp":  12,
	".divx": 13,
}

type mediaFileSelection struct {
	OrderedIDs      []string
	PreferredID     string
	PreferredLabel  string
	PreferredReason string
	RejectionReason string // Set when selection is rejected (e.g., target episode not found)
}

func (s *mediaFileSelection) promotePreferredToFront() {
	if s == nil {
		return
	}
	if s.PreferredID == "" || len(s.OrderedIDs) == 0 {
		return
	}
	for idx, id := range s.OrderedIDs {
		if id == s.PreferredID {
			if idx != 0 {
				s.OrderedIDs[0], s.OrderedIDs[idx] = s.OrderedIDs[idx], s.OrderedIDs[0]
			}
			return
		}
	}
}

// selectMediaFiles returns a selection structure that includes only media file IDs (for caching)
// while designating a preferred playable file for streaming.
func selectMediaFiles(files []File, hints mediaresolve.SelectionHints) *mediaFileSelection {
	type candidate struct {
		id       string
		label    string
		priority int
		size     int64
	}

	if len(files) == 0 {
		return nil
	}

	orderedIDs := make([]string, 0, len(files))
	var candidates []candidate
	var resolverCandidates []mediaresolve.Candidate
	bestIdx := -1
	isBDMV := false

	for _, file := range files {
		id := fmt.Sprintf("%d", file.ID)

		// Detect BDMV (Blu-ray) structure
		if strings.Contains(strings.ToUpper(file.Path), "/BDMV/STREAM/") {
			isBDMV = true
		}

		ext := strings.ToLower(path.Ext(file.Path))
		priority, ok := mediaExtensionPriority[ext]
		if !ok {
			// Skip non-media files - don't add them to orderedIDs
			continue
		}
		if mediaresolve.IsNonContentCandidate(file.Path) {
			log.Printf("[debrid-playback] excluding non-content media file: %q", file.Path)
			continue
		}

		// Only add media files to the ordered list
		orderedIDs = append(orderedIDs, id)

		candidates = append(candidates, candidate{
			id:       id,
			label:    file.Path,
			priority: priority,
			size:     file.Bytes,
		})
		resolverCandidates = append(resolverCandidates, mediaresolve.Candidate{
			Label:    file.Path,
			Priority: priority,
		})
		idx := len(candidates) - 1
		if bestIdx == -1 || candidates[idx].priority < candidates[bestIdx].priority {
			bestIdx = idx
		}
	}

	if len(candidates) == 0 {
		return nil
	}

	selection := &mediaFileSelection{
		OrderedIDs: orderedIDs,
	}

	if len(candidates) == 1 {
		// For single-file torrents, validate the file matches the target episode
		// This prevents playing the wrong episode when absolute numbering differs from S##E##
		if hints.TargetSeason > 0 && hints.TargetEpisode > 0 {
			targetCode := mediaresolve.EpisodeCode{Season: hints.TargetSeason, Episode: hints.TargetEpisode}
			matchesSeasonEpisode := mediaresolve.CandidateMatchesEpisode(candidates[0].label, targetCode) || mediaresolve.CandidateMatchesEpisodeAlias(candidates[0].label, hints.AlternateEpisodes)
			matchesAbsolute := mediaresolve.CandidateMatchesSelectionAbsolute(candidates[0].label, hints)
			// For daily shows, use exact date match only - no tolerance.
			// Adjacent dates are different episodes, so tolerance would match the WRONG episode.
			matchesDailyDate := hints.IsDaily && hints.TargetAirDate != "" &&
				mediaresolve.CandidateMatchesDailyDate(candidates[0].label, hints.TargetAirDate, 0)

			if !matchesSeasonEpisode && !matchesAbsolute && !matchesDailyDate {
				var rejectionMsg string
				if hints.IsDaily && hints.TargetAirDate != "" {
					rejectionMsg = fmt.Sprintf("single file %q does not match target S%02dE%02d or date %s",
						candidates[0].label, hints.TargetSeason, hints.TargetEpisode, hints.TargetAirDate)
				} else if hints.AbsoluteEpisodeNumber > 0 {
					rejectionMsg = fmt.Sprintf("single file %q does not match target S%02dE%02d or absolute ep %d",
						candidates[0].label, hints.TargetSeason, hints.TargetEpisode, hints.AbsoluteEpisodeNumber)
				} else {
					rejectionMsg = fmt.Sprintf("single file %q does not match target S%02dE%02d",
						candidates[0].label, hints.TargetSeason, hints.TargetEpisode)
				}
				log.Printf("[debrid-playback] rejecting result: %s", rejectionMsg)
				return &mediaFileSelection{
					RejectionReason: rejectionMsg,
				}
			}

			// Log which matching method succeeded
			if matchesDailyDate && !matchesSeasonEpisode && !matchesAbsolute {
				log.Printf("[debrid-playback] single file matched by daily date %s", hints.TargetAirDate)
			} else if matchesAbsolute && !matchesSeasonEpisode {
				log.Printf("[debrid-playback] single file matched by absolute episode %d", hints.AbsoluteEpisodeNumber)
			}
		}

		selection.PreferredID = candidates[0].id
		selection.PreferredLabel = candidates[0].label
		selection.PreferredReason = "only playable file found"
		selection.promotePreferredToFront()
		return selection
	}

	// For BDMV (Blu-ray) structures, select the largest file as it's the main feature.
	// BDMV files are named numerically (00000.m2ts, 00001.m2ts, etc.) so title matching
	// doesn't work. The main movie is always significantly larger than bonus content.
	if isBDMV {
		largestIdx := 0
		for idx, cand := range candidates {
			if cand.size > candidates[largestIdx].size {
				largestIdx = idx
			}
		}
		selection.PreferredID = candidates[largestIdx].id
		selection.PreferredLabel = candidates[largestIdx].label
		selection.PreferredReason = fmt.Sprintf("BDMV largest file (%d MB)", candidates[largestIdx].size/(1024*1024))
		selection.promotePreferredToFront()
		log.Printf("[debrid-playback] BDMV structure detected, selecting largest file: %s (%d bytes)", candidates[largestIdx].label, candidates[largestIdx].size)
		return selection
	}

	selectedIdx, reason := mediaresolve.SelectBestCandidate(resolverCandidates, hints)
	if selectedIdx == -1 {
		// Check if we were looking for a specific episode that wasn't found
		// In this case, reject the result entirely rather than falling back
		if hints.TargetEpisode > 0 && hints.TargetSeason > 0 {
			var rejectionMsg string
			if hints.IsDaily && hints.TargetAirDate != "" {
				rejectionMsg = fmt.Sprintf("target episode S%02dE%02d (date: %s) not found in torrent", hints.TargetSeason, hints.TargetEpisode, hints.TargetAirDate)
			} else if hints.AbsoluteEpisodeNumber > 0 {
				rejectionMsg = fmt.Sprintf("target episode S%02dE%02d (abs: %d) not found in torrent", hints.TargetSeason, hints.TargetEpisode, hints.AbsoluteEpisodeNumber)
			} else {
				rejectionMsg = fmt.Sprintf("target episode S%02dE%02d not found in torrent", hints.TargetSeason, hints.TargetEpisode)
			}
			log.Printf("[debrid-playback] rejecting result: %s", rejectionMsg)
			return &mediaFileSelection{
				RejectionReason: rejectionMsg,
			}
		}
		selectedIdx = bestIdx
		reason = "fallback to extension priority"
	}

	selection.PreferredID = candidates[selectedIdx].id
	selection.PreferredLabel = candidates[selectedIdx].label
	selection.PreferredReason = reason
	selection.promotePreferredToFront()

	return selection
}

// bitmapSubtitleCodecs maps codec names to their display type
var bitmapSubtitleCodecs = map[string]string{
	"hdmv_pgs_subtitle": "PGS",
	"dvd_subtitle":      "VOBSUB",
	"dvdsub":            "VOBSUB",
	"pgssub":            "PGS",
}

// TrackProbeResult holds audio and subtitle track information from probing.
type TrackProbeResult struct {
	AudioTracks    []AudioTrackInfo
	SubtitleTracks []SubtitleTrackInfo
}

// probeAllTracks probes a URL for audio and subtitle track information.
// Unlike the HLS probe, this function includes bitmap subtitles with isBitmap flag.
func (s *HealthService) probeAllTracks(ctx context.Context, streamURL string) (*TrackProbeResult, error) {
	return s.probeAllTracksWithTimeout(ctx, streamURL, 20*time.Second)
}

func (s *HealthService) probeAllTracksWithTimeout(ctx context.Context, streamURL string, timeout time.Duration) (*TrackProbeResult, error) {
	if s.ffprobePath == "" {
		return nil, fmt.Errorf("ffprobe not configured")
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	probeURL, requestHeaders := streamheaders.Extract(streamURL)
	args := []string{
		"-v", "error",
		"-print_format", "json",
		"-show_streams",
		"-analyzeduration", "10000000", // 10 seconds
		"-probesize", "10000000", // 10MB
	}
	if headerValue := streamheaders.FFmpegValue(requestHeaders); headerValue != "" {
		args = append(args, "-headers", headerValue)
	}
	args = append(args, probeURL)

	var stdout, stderr bytes.Buffer
	isTorboxDownload := torboxrate.IsDownloadURL(probeURL)
	for attempt := 0; ; attempt++ {
		if isTorboxDownload {
			if err := torboxrate.Downloads.Wait(probeCtx, probeURL); err != nil {
				return nil, fmt.Errorf("ffprobe cooldown wait: %w", err)
			}
		}

		stdout.Reset()
		stderr.Reset()
		cmd := exec.CommandContext(probeCtx, s.ffprobePath, args...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err == nil {
			break
		}

		probeError := strings.ToLower(stderr.String())
		if !isTorboxDownload || (!strings.Contains(probeError, "429") && !strings.Contains(probeError, "too many requests")) {
			return nil, fmt.Errorf("ffprobe failed: %w (stderr: %s)", err, stderr.String())
		}
		delay := torboxrate.Downloads.Record(probeURL, "", stderr.Bytes())
		if attempt >= 1 {
			return nil, fmt.Errorf("ffprobe failed after TorBox rate-limit retry: %w (stderr: %s)", err, stderr.String())
		}
		log.Printf("[debrid-health] TorBox CDN rate limited track probe; retrying after %s", delay.Round(time.Millisecond))
	}

	var result struct {
		Streams []struct {
			Index       int               `json:"index"`
			CodecType   string            `json:"codec_type"`
			CodecName   string            `json:"codec_name"`
			Profile     string            `json:"profile"`
			Tags        map[string]string `json:"tags"`
			Disposition map[string]int    `json:"disposition"`
		} `json:"streams"`
	}

	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		return nil, fmt.Errorf("parse ffprobe output: %w", err)
	}

	probeResult := &TrackProbeResult{}

	for _, stream := range result.Streams {
		codec := strings.ToLower(strings.TrimSpace(stream.CodecName))

		switch stream.CodecType {
		case "audio":
			lang := ""
			title := ""
			if stream.Tags != nil {
				lang = stream.Tags["language"]
				title = stream.Tags["title"]
			}
			probeResult.AudioTracks = append(probeResult.AudioTracks, AudioTrackInfo{
				Index:    stream.Index,
				Language: lang,
				Codec:    codec,
				Profile:  strings.TrimSpace(stream.Profile),
				Title:    title,
			})

		case "subtitle":
			lang := ""
			title := ""
			isForced := false
			if stream.Tags != nil {
				lang = stream.Tags["language"]
				title = stream.Tags["title"]
			}
			if stream.Disposition != nil {
				isForced = stream.Disposition["forced"] > 0
			}

			// Check if this is a bitmap subtitle
			isBitmap := false
			bitmapType := ""
			if bt, ok := bitmapSubtitleCodecs[codec]; ok {
				isBitmap = true
				bitmapType = bt
			}

			probeResult.SubtitleTracks = append(probeResult.SubtitleTracks, SubtitleTrackInfo{
				Index:      stream.Index,
				Language:   lang,
				Codec:      codec,
				Title:      title,
				Forced:     isForced,
				IsBitmap:   isBitmap,
				BitmapType: bitmapType,
			})
		}
	}

	log.Printf("[debrid-health] track probe: audio=%d subtitle=%d", len(probeResult.AudioTracks), len(probeResult.SubtitleTracks))
	return probeResult, nil
}

// probeTracksAsync probes tracks in the background and caches the results.
func (s *HealthService) probeTracksAsync(infoHash, downloadURL string) {
	defer func() {
		// Clear probing state when done
		s.probingMu.Lock()
		delete(s.probing, infoHash)
		s.probingMu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	entry := &trackCacheEntry{
		expiresAt: time.Now().Add(2 * time.Hour), // Cache for 2 hours
	}

	tracks, err := s.probeAllTracks(ctx, downloadURL)
	if err != nil {
		log.Printf("[debrid-health] async track probe failed for %s: %v", infoHash, err)
		entry.probeError = err.Error()
	} else {
		entry.audioTracks = tracks.AudioTracks
		entry.subtitleTracks = tracks.SubtitleTracks
		log.Printf("[debrid-health] async track probe complete for %s: %d audio, %d subtitle",
			infoHash, len(tracks.AudioTracks), len(tracks.SubtitleTracks))
	}

	// Store in cache
	s.trackCacheMu.Lock()
	s.trackCache[infoHash] = entry
	s.trackCacheMu.Unlock()
}
