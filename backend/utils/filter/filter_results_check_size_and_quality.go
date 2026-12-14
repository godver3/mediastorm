package filter

import (
	"fmt"
	"log"
	"strings"
)

func (fp *resultFilterPass) checkSizeAndQuality() (done bool) {

	// Normalize series pack metadata regardless of whether a size limit is
	// configured. The UI and ranking both need to know whether SizeBytes is
	// a pack total or the size of the selected playable file.
	if !fp.opts.IsMovie && fp.result.SizeBytes > 0 {
		normalizePackSizeMetadata(&fp.result, fp.parsed, fp.isCompletePack, fp.episodeOpts)
	}

	// Check size limits if configured
	if fp.result.SizeBytes > 0 {
		sizeGB := float64(fp.result.SizeBytes) / (1024 * 1024 * 1024)

		if fp.opts.IsMovie && fp.opts.MaxSizeMovieGB > 0 {
			if sizeGB > fp.opts.MaxSizeMovieGB {
				reason := fmt.Sprintf("size %.1f GB > %.1f GB limit", sizeGB, fp.opts.MaxSizeMovieGB)
				log.Printf("[filter] Rejecting %q: %s (movie)", fp.result.Title, reason)
				fp.rejectOversize(fp.result, reason)
				return true
			}
		} else if !fp.opts.IsMovie && fp.opts.MaxSizeEpisodeGB > 0 {
			effectiveSizeGB := float64(fp.result.EffectiveItemSizeBytes()) / (1024 * 1024 * 1024)
			// A pack total with no usable item count cannot be evaluated safely.
			if fp.result.EpisodeCount == 0 && !fp.result.SizePerFile && fp.isCompletePack {
				effectiveSizeGB = 0
			}
			if effectiveSizeGB > fp.opts.MaxSizeEpisodeGB {
				reason := fmt.Sprintf("size %.1f GB > %.1f GB limit", effectiveSizeGB, fp.opts.MaxSizeEpisodeGB)
				log.Printf("[filter] Rejecting %q: %s (episode)", fp.result.Title, reason)
				fp.rejectOversize(fp.result, reason)
				return true
			}
		}
	}

	// Check resolution limits if configured
	if fp.opts.MaxResolution != "" {
		maxRes := resolutionToNumeric(fp.opts.MaxResolution)
		var parsedRes int
		var resSource string
		if fp.parsed.Resolution != "" {
			parsedRes = resolutionToNumeric(fp.parsed.Resolution)
			resSource = fp.parsed.Resolution
		}
		// Fallback: extract resolution from title if parsett didn't detect it
		if parsedRes == 0 {
			parsedRes = extractResolutionFromTitle(fp.result.Title)
			if parsedRes > 0 {
				resSource = resolutionToString(parsedRes)
			}
		}
		if parsedRes == 0 && fp.skipNameFiltering {
			resSource = fp.result.Attributes["resolution"]
			parsedRes = resolutionToNumeric(resSource)
		}
		// Only filter if we can parse both resolutions
		if maxRes > 0 && parsedRes > 0 && parsedRes > maxRes {
			reason := fmt.Sprintf("resolution %s > %s limit", resSource, fp.opts.MaxResolution)
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}
	}

	// Opaque filenames can still carry structured quality metadata.
	if fp.skipNameFiltering && len(fp.parsed.HDR) == 0 && fp.result.Attributes["hdr"] != "" {
		parsedCopy := *fp.parsed
		parsedCopy.HDR = strings.FieldsFunc(fp.result.Attributes["hdr"], func(r rune) bool { return r == ',' || r == '|' })
		fp.parsed = &parsedCopy
	}
	// Check HDR/DV status
	hasHDR := len(fp.parsed.HDR) > 0
	hasDV := hasDolbyVision(fp.parsed.HDR)

	// Apply HDR/DV policy filtering
	// "none" = exclude all HDR/DV (only SDR allowed)
	// "hdr" = allow SDR + HDR + DV with HDR fallback (DV profile 5 exclusion happens at probe time)
	// "hdr_dv" = allow everything (no filtering)
	switch fp.opts.HDRDVPolicy {
	case HDRDVPolicyNoExclusion:
		// Exclude all HDR/DV content - only allow SDR
		if hasHDR || hasDV {
			reason := "HDR/DV policy excludes HDR content"
			log.Printf("[filter] Rejecting %q: %s", fp.result.Title, reason)
			fp.reject(fp.result, reason)
			return true
		}
	case HDRDVPolicyIncludeHDR:
		// Allow SDR, HDR, and DV with HDR fallback
		// DV profile 5 (no HDR fallback) detection requires ffprobe and happens during prequeue
		// Text-based filtering can't reliably detect DV profile, so we allow all DV here
		// and let the probe phase reject incompatible profiles
	case HDRDVPolicyIncludeHDRDV:
		// Allow everything - no HDR/DV filtering
	}

	// Store HDR info in attributes for downstream sorting
	if fp.result.Attributes == nil {
		fp.result.Attributes = make(map[string]string)
	}
	if hasHDR {
		fp.result.Attributes["hdr"] = strings.Join(fp.parsed.HDR, ",")
		if hasDolbyVision(fp.parsed.HDR) {
			fp.result.Attributes["hasDV"] = "true"
		}
	}

	// Use parsed resolution from parsett (more accurate than scraper detection)
	// This fixes issues like "wolfmax4k" provider name triggering false 4K detection
	if fp.parsed.Resolution != "" {
		fp.result.Attributes["resolution"] = fp.parsed.Resolution
	}

	// These explicit audio labels are common on Polish releases whose
	// indexer omits structured languages. Do not infer audio from PL.SUBS.
	if strings.TrimSpace(fp.result.Attributes["languages"]) == "" && polishAudioReleasePattern.MatchString(fp.result.Title) {
		fp.result.Attributes["languages"] = "pol"
		fp.result.Attributes["languageSource"] = "release audio label"
	}

	// Store additional parsed metadata for frontend badge display
	if fp.parsed.Title != "" {
		fp.result.Attributes["parsedTitle"] = fp.parsed.Title
	}
	if fp.parsed.Quality != "" {
		fp.result.Attributes["quality"] = fp.parsed.Quality
	}
	if fp.parsed.Codec != "" {
		fp.result.Attributes["codec"] = fp.parsed.Codec
	}
	if len(fp.parsed.Audio) > 0 {
		fp.result.Attributes["audio"] = strings.Join(fp.parsed.Audio, ",")
	}
	if len(fp.parsed.Channels) > 0 {
		fp.result.Attributes["channels"] = strings.Join(fp.parsed.Channels, ",")
	}
	if fp.parsed.BitDepth != "" {
		fp.result.Attributes["bitDepth"] = fp.parsed.BitDepth
	}
	if fp.parsed.Group != "" {
		fp.result.Attributes["group"] = fp.parsed.Group
	}

	bindPackEpisodeAliases(&fp.result, fp.opts, fp.parsed)

	// Result passed all filters
	fp.accept(fp.result)
	return false
}
