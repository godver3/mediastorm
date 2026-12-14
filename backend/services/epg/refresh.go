package epg

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"novastream/models"
)

// Refresh fetches and parses EPG data from all configured sources.
func (s *Service) Refresh(ctx context.Context) error {
	s.mu.Lock()
	if s.refreshing {
		s.mu.Unlock()
		log.Println("[epg] refresh already in progress, skipping duplicate request")
		return nil // Not an error - refresh is happening, which is what we want
	}
	s.refreshing = true
	s.lastError = ""
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.refreshing = false
		s.mu.Unlock()
	}()

	settings, err := s.cfgManager.Load()
	if err != nil {
		s.mu.Lock()
		s.lastError = err.Error()
		s.mu.Unlock()
		return fmt.Errorf("failed to load settings: %w", err)
	}

	sourceEPGConfigured := 0
	sourceEPGEnabled := 0
	for _, source := range configuredLiveSources(settings) {
		if strings.TrimSpace(source.EPG.XmltvUrl) != "" || len(source.EPG.Sources) > 0 {
			sourceEPGConfigured++
		}
		if liveSourceEnabled(source) && source.EPG.Enabled {
			sourceEPGEnabled++
		}
	}
	xtreamSources := collectXtreamSources(settings)
	m3uSourceCount, xtreamSourceCount := configuredSourceModeCounts(settings)
	log.Printf("[epg] refresh config: globalEnabled=%v configuredSources=%d m3uSources=%d xtreamSourcesConfigured=%d globalXMLTVConfigured=%v globalEPGSources=%d sourceEPGConfigured=%d sourceEPGEnabled=%d xtreamEPGFetchSources=%d",
		settings.Live.EPG.Enabled,
		len(configuredLiveSources(settings)),
		m3uSourceCount,
		xtreamSourceCount,
		strings.TrimSpace(settings.Live.EPG.XmltvUrl) != "",
		len(settings.Live.EPG.Sources),
		sourceEPGConfigured,
		sourceEPGEnabled,
		len(xtreamSources),
	)

	if !isEPGRefreshEnabled(settings) && len(s.hdHomeRunSources(settings)) == 0 {
		return errors.New("EPG is disabled")
	}

	// Create new schedule
	newSchedule := &models.EPGSchedule{
		Channels:    make(map[string]models.EPGChannel),
		Programs:    make(map[string][]models.EPGProgram),
		LastUpdated: time.Now().UTC(),
	}
	var refreshErrors []string
	hdSources := s.hdHomeRunSources(settings)
	for _, source := range hdSources {
		if err := s.fetchHDHomeRunEPG(ctx, source, newSchedule); err != nil {
			refreshErrors = append(refreshErrors, fmt.Sprintf("HDHomeRun %s: %v", source.Name, err))
		}
	}

	hdChannelIDs := make(map[string]bool, len(newSchedule.Programs))
	for id := range newSchedule.Programs {
		hdChannelIDs[id] = true
	}

	for _, source := range xtreamSources {
		sourceSettings := source.settings
		log.Printf("[epg] fetching Xtream EPG source name=%q proxyConfigured=%v", source.name, strings.TrimSpace(sourceSettings.Live.ProxyURL) != "")
		guide := newGuidePart()
		err := s.fetchXtreamEPG(ctx, &sourceSettings, guide)
		if _, skipped := mergeGuide(newSchedule, guide); skipped > 0 {
			log.Printf("[epg] Xtream EPG source name=%q: %d programmes left out, already covered by an earlier source", source.name, skipped)
		}
		if err != nil {
			log.Printf("[epg] Xtream EPG fetch failed for source name=%q: %v", source.name, err)
			refreshErrors = append(refreshErrors, fmt.Sprintf("%s Xtream EPG: %v", source.name, err))
		} else {
			newSchedule.SourceType = "xtream"
		}
	}

	xmltvSources := collectXMLTVSources(settings)
	discovered := s.discoverPlaylistHeaders(ctx, settings)
	seenGuides := make(map[string]bool)
	for _, source := range xmltvSources {
		seenGuides[source.url] = true
	}
	discoveredCount := 0
	for _, source := range discovered {
		if !seenGuides[source.url] {
			xmltvSources = append(xmltvSources, source)
			seenGuides[source.url] = true
			discoveredCount++
		}
	}
	log.Printf("[epg] guide sources resolved configuredOrInferred=%d playlistHeaders=%d", len(xmltvSources)-discoveredCount, discoveredCount)
	s.mu.Lock()
	s.discoveredSourceCount = discoveredCount
	s.mu.Unlock()
	for _, source := range xmltvSources {
		log.Printf("[epg] fetching XMLTV source name=%q proxyConfigured=%v", source.name, strings.TrimSpace(source.proxyURL) != "")
		beforeChannels := len(newSchedule.Channels)
		beforePrograms := 0
		for _, programs := range newSchedule.Programs {
			beforePrograms += len(programs)
		}
		var userAgents []string
		if source.inferred {
			userAgents = xtreamUserAgents
		}
		guide := newGuidePart()
		err := s.fetchXMLTVWithProxyAndUserAgents(ctx, source.url, source.proxyURL, guide, userAgents)
		_, skippedPrograms := mergeGuide(newSchedule, guide)
		if err != nil {
			if source.inferred {
				err = errors.New("discovered guide fetch failed")
			}
			log.Printf("[epg] failed to fetch XMLTV source name=%q: %v", source.name, err)
			refreshErrors = append(refreshErrors, fmt.Sprintf("%s: %v", source.name, err))
		} else if newSchedule.SourceType == "" {
			newSchedule.SourceType = "xmltv"
		}
		afterPrograms := 0
		for _, programs := range newSchedule.Programs {
			afterPrograms += len(programs)
		}
		log.Printf("[epg] XMLTV source parsed name=%q addedChannels=%d addedPrograms=%d coveredPrograms=%d totalChannels=%d totalPrograms=%d",
			source.name,
			len(newSchedule.Channels)-beforeChannels,
			afterPrograms-beforePrograms,
			skippedPrograms,
			len(newSchedule.Channels),
			afterPrograms,
		)
	}

	if newSchedule.SourceType == "" && len(xmltvSources) > 0 {
		newSchedule.SourceType = "xmltv"
	}

	for _, source := range xtreamSources {
		sourceSettings := source.settings
		if err := s.supplementWithXtreamPerChannel(ctx, &sourceSettings, newSchedule); err != nil {
			log.Printf("[epg] per-channel supplement failed for source name=%q (non-fatal): %v", source.name, err)
			refreshErrors = append(refreshErrors, fmt.Sprintf("%s per-channel EPG: %v", source.name, err))
		}
	}

	// A source that failed must not wipe its channels: carry over the previous schedule's
	// entries for any channel the refresh returned nothing for.
	// (When nothing fresh arrived at all, the zero-programs check below keeps the old schedule.)
	if len(refreshErrors) > 0 && countSchedulePrograms(newSchedule) > 0 {
		s.mu.RLock()
		prev := s.schedule
		s.mu.RUnlock()
		if prev != nil {
			for id, programs := range prev.Programs {
				if len(newSchedule.Programs[id]) == 0 && len(programs) > 0 {
					newSchedule.Programs[id] = append([]models.EPGProgram(nil), programs...)
					if ch, ok := prev.Channels[id]; ok {
						if _, exists := newSchedule.Channels[id]; !exists {
							newSchedule.Channels[id] = ch
						}
					}
				}
			}
		}
	}

	// Prune old programs based on retention
	retentionDays := settings.Live.EPG.RetentionDays
	if retentionDays <= 0 {
		retentionDays = 7
	}
	cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	futureDays := retentionDays
	if len(hdSources) > 0 && futureDays < 14 {
		futureDays = 14
	}
	futureLimit := time.Now().Add(time.Duration(retentionDays) * 24 * time.Hour)
	hdFutureLimit := time.Now().Add(time.Duration(futureDays) * 24 * time.Hour)

	// When a time offset is configured, programs are shifted at display time.
	// Extend both cutoffs by the absolute offset to avoid premature pruning.
	if offsetMin := settings.Live.EPG.TimeOffsetMinutes; offsetMin != 0 {
		abs := time.Duration(offsetMin) * time.Minute
		if abs < 0 {
			abs = -abs
		}
		cutoff = cutoff.Add(-abs)
		futureLimit = futureLimit.Add(abs)
		hdFutureLimit = hdFutureLimit.Add(abs)
	}

	for channelID, programs := range newSchedule.Programs {
		channelFutureLimit := futureLimit
		if hdChannelIDs[channelID] {
			channelFutureLimit = hdFutureLimit
		}
		var filtered []models.EPGProgram
		for _, prog := range programs {
			if prog.Stop.After(cutoff) && prog.Start.Before(channelFutureLimit) {
				filtered = append(filtered, prog)
			}
		}
		newSchedule.Programs[channelID] = filtered
		if hdChannelIDs[channelID] && len(filtered) != len(programs) {
			log.Printf("[hdhomerun-epg] retention channel=%q before=%d after=%d cutoff=%s futureLimit=%s", channelID, len(programs), len(filtered), cutoff.UTC().Format(time.RFC3339), channelFutureLimit.UTC().Format(time.RFC3339))
		}
	}

	programCount := countSchedulePrograms(newSchedule)
	if programCount == 0 {
		detail := "no guide programs were returned by the configured EPG sources"
		if len(refreshErrors) > 0 {
			detail = strings.Join(refreshErrors, "; ")
		}
		refreshErr := fmt.Errorf("EPG refresh produced no usable guide data: %s", detail)
		s.mu.Lock()
		s.lastError = refreshErr.Error()
		s.mu.Unlock()
		log.Printf("[epg] refresh failed; retaining previous schedule: %v", refreshErr)
		return refreshErr
	}

	compactSchedule(newSchedule)

	// Only replace the schedule after the refresh produced usable guide data.
	s.mu.Lock()
	s.schedule = newSchedule
	s.rebuildScheduleIndexLocked()
	if len(refreshErrors) > 0 {
		s.lastError = strings.Join(refreshErrors, "; ")
	} else {
		s.lastError = ""
	}
	s.mu.Unlock()

	// Save to disk
	if err := s.saveToDisk(); err != nil {
		log.Printf("[epg] failed to save EPG to disk: %v", err)
	}
	releaseGuideMemory()

	now := time.Now().UTC()
	coverage := scheduleCoverage(newSchedule, now)
	withPrograms, upcoming, _, latest, hoursLeft := coverage.logFields(now)
	log.Printf("[epg] refresh complete: %d channels, %d programs channelsWithPrograms=%d channelsUpcoming=%d latestStop=%s hoursLeft=%d",
		len(newSchedule.Channels), programCount, withPrograms, upcoming, latest, hoursLeft)
	if coverage.exhausted() {
		log.Printf("[epg] refresh returned a guide that is already mostly over; the source likely publishes only the current event per channel")
	}

	return nil
}

// newGuidePart is an empty schedule one guide source is read into before
// mergeGuide adds it to the refresh's schedule.
func newGuidePart() *models.EPGSchedule {
	return &models.EPGSchedule{
		Channels: make(map[string]models.EPGChannel),
		Programs: make(map[string][]models.EPGProgram),
	}
}

// mergeGuide adds one guide source to dst. Sources are merged in priority
// order, and a channel's programmes belong to the sources before: a later
// source only fills time the channel has no programme for yet (a guide that
// reaches further ahead, say). Taking every source's programmes listed a
// channel covered by two guides twice, a few minutes apart where the guides
// disagree. Channel metadata is replaced as before. It returns how many
// programmes were added and how many were left out as already covered.
func mergeGuide(dst, src *models.EPGSchedule) (added, covered int) {
	for id, ch := range src.Channels {
		dst.Channels[id] = ch
	}
	for id, progs := range src.Programs {
		earlier := dst.Programs[id]
		if len(earlier) == 0 {
			dst.Programs[id] = progs
			added += len(progs)
			continue
		}
		// Placeholder blocks ("No information", one entry per day) don't count
		// as coverage: a later guide's real schedule replaces them.
		var real, filler []models.EPGProgram
		for _, p := range earlier {
			if isPlaceholderProgram(p) {
				filler = append(filler, p)
			} else {
				real = append(real, p)
			}
		}
		cov := newCoverage(real)
		var fresh []models.EPGProgram
		for _, prog := range progs {
			if cov.overlaps(prog) {
				covered++
				continue
			}
			fresh = append(fresh, prog)
			added++
		}
		merged := real
		if len(fresh) == 0 {
			merged = append(merged, filler...)
		} else {
			freshCov := newCoverage(fresh)
			for _, p := range filler {
				if !freshCov.overlaps(p) {
					merged = append(merged, p)
				}
			}
			merged = append(merged, fresh...)
		}
		sort.SliceStable(merged, func(i, j int) bool { return merged[i].Start.Before(merged[j].Start) })
		dst.Programs[id] = merged
	}
	return added, covered
}

// maxRealProgramDuration separates real programmes from placeholder blocks.
const maxRealProgramDuration = 6 * time.Hour

func isPlaceholderProgram(p models.EPGProgram) bool {
	return p.Stop.Sub(p.Start) > maxRealProgramDuration
}

// coverage answers "does this programme overlap any of these" in O(log n).
type coverage struct {
	starts  []time.Time
	maxStop []time.Time // maxStop[i] is the latest Stop among the first i+1 by start
}

func newCoverage(progs []models.EPGProgram) coverage {
	sorted := append([]models.EPGProgram(nil), progs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start.Before(sorted[j].Start) })
	c := coverage{starts: make([]time.Time, len(sorted)), maxStop: make([]time.Time, len(sorted))}
	for i, p := range sorted {
		c.starts[i] = p.Start
		c.maxStop[i] = p.Stop
		if i > 0 && c.maxStop[i-1].After(p.Stop) {
			c.maxStop[i] = c.maxStop[i-1]
		}
	}
	return c
}

func (c coverage) overlaps(prog models.EPGProgram) bool {
	// Programmes starting before prog ends overlap it iff one of them stops after it starts.
	n := sort.Search(len(c.starts), func(i int) bool { return !c.starts[i].Before(prog.Stop) })
	return n > 0 && c.maxStop[n-1].After(prog.Start)
}
