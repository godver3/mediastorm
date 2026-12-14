package epg

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novastream/models"
)

// GetNowPlaying returns current and next programs for the specified channel IDs.
// The optional timeOffset shifts the effective "now" used for determining
// current/next programs (negative offset = look earlier in stored data).
func (s *Service) GetNowPlaying(channelIDs []string, timeOffset ...time.Duration) []models.EPGNowPlaying {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now().UTC()
	if len(timeOffset) > 0 {
		now = now.Add(timeOffset[0])
	}
	result := make([]models.EPGNowPlaying, 0, len(channelIDs))

	programsFor := s.programResolverLocked()
	for _, channelID := range channelIDs {
		np := models.EPGNowPlaying{ChannelID: channelID}
		programs := programsFor(channelID)

		for i, prog := range programs {
			// Check if this is the current program
			if prog.Start.Before(now) && prog.Stop.After(now) {
				np.Current = &programs[i]
				// Get next program
				if i+1 < len(programs) {
					np.Next = &programs[i+1]
				}
				break
			}
			// Check if this is the next upcoming program
			if prog.Start.After(now) && np.Current == nil {
				np.Next = &programs[i]
				break
			}
		}

		result = append(result, np)
	}

	return result
}

// programResolverLocked maps a playlist channel ID to its guide programmes: the
// exact (lowercased) ID first, then normalized ID / display-name indexes built
// once per call. Callers hold s.mu.
func (s *Service) programResolverLocked() func(channelID string) []models.EPGProgram {
	// Build normalized lookup indexes once for the entire batch. The previous fallback
	// linearly scanned the full EPG for every unmatched playlist channel, turning large
	// sports lookups into O(playlist × EPG). Ambiguous normalized keys are deliberately
	// omitted rather than silently binding a channel to the wrong guide entry.
	byNormalizedID := make(map[string][]models.EPGProgram, len(s.schedule.Programs))
	ambiguousIDs := make(map[string]struct{})
	for epgChannelID, programs := range s.schedule.Programs {
		key := normalizeChannelID(epgChannelID)
		if _, exists := byNormalizedID[key]; exists {
			delete(byNormalizedID, key)
			ambiguousIDs[key] = struct{}{}
		} else if _, ambiguous := ambiguousIDs[key]; !ambiguous {
			byNormalizedID[key] = programs
		}
	}
	byNormalizedName := make(map[string]string, len(s.schedule.Channels))
	ambiguousNames := make(map[string]struct{})
	for epgChannelID, channel := range s.schedule.Channels {
		programs := s.schedule.Programs[epgChannelID]
		if len(programs) == 0 {
			continue
		}
		// HDHomeRun XMLTV commonly lists the number first and the callsign in
		// another display-name. Repeated aliases of the same station are safe;
		// aliases shared by different stations must remain unresolved.
		for _, name := range append([]string{channel.Name}, channel.Aliases...) {
			key := normalizeChannelID(name)
			if key == "" {
				continue
			}
			if existingID, exists := byNormalizedName[key]; exists && existingID != epgChannelID {
				delete(byNormalizedName, key)
				ambiguousNames[key] = struct{}{}
			} else if _, ambiguous := ambiguousNames[key]; !ambiguous {
				byNormalizedName[key] = epgChannelID
			}
		}
	}

	return func(channelID string) []models.EPGProgram {
		programs := s.schedule.Programs[strings.ToLower(channelID)]
		if len(programs) == 0 {
			key := normalizeChannelID(channelID)
			programs = byNormalizedID[key]
			if len(programs) == 0 {
				if matchedID, ok := s.exactNameIndex[exactChannelName(channelID)]; ok {
					programs = s.schedule.Programs[matchedID]
				} else if matchedID, ok := byNormalizedName[key]; ok {
					programs = s.schedule.Programs[matchedID]
				}
			}
		}
		return programs
	}
}

// ChannelsAiring returns the channel IDs (as passed) with a programme whose
// title satisfies match and that overlaps [from, to). The guide search uses it
// so a show later tonight finds its channel, not only what is on now or next.
func (s *Service) ChannelsAiring(channelIDs []string, from, to time.Time, match func(title string) bool) map[string]struct{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	programsFor := s.programResolverLocked()
	found := make(map[string]struct{})
	for _, channelID := range channelIDs {
		for _, prog := range programsFor(channelID) {
			if prog.Stop.After(from) && prog.Start.Before(to) && match(prog.Title) {
				found[channelID] = struct{}{}
				break
			}
		}
	}
	return found
}

// GetSchedule returns programs for a channel within a time range.
func (s *Service) GetSchedule(channelID string, start, end time.Time) []models.EPGProgram {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Normalize channel ID to lowercase for lookup (EPG data is stored lowercase)
	lookupID := strings.ToLower(channelID)

	// Try to find programs with normalized channel ID
	programs := s.schedule.Programs[lookupID]

	// If no match, try to find by other matching strategies
	if len(programs) == 0 {
		programs = s.findProgramsByChannelMatch(channelID)
	}

	var result []models.EPGProgram
	for _, prog := range programs {
		// Include programs that overlap with the time range
		if prog.Stop.After(start) && prog.Start.Before(end) {
			result = append(result, prog)
		}
	}

	return result
}

// GetScheduleMultiple returns programs for multiple channels within a time range.
// This is optimized for the EPG grid view by fetching all data in a single call.
func (s *Service) GetScheduleMultiple(channelIDs []string, start, end time.Time) map[string][]models.EPGProgram {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make(map[string][]models.EPGProgram, len(channelIDs))

	for _, channelID := range channelIDs {
		// Normalize channel ID to lowercase for lookup (EPG data is stored lowercase)
		lookupID := strings.ToLower(channelID)

		// Try to find programs with normalized channel ID
		programs := s.schedule.Programs[lookupID]

		// If no match, try to find by other matching strategies
		if len(programs) == 0 {
			programs = s.findProgramsByChannelMatch(channelID)
		}

		var channelPrograms []models.EPGProgram
		for _, prog := range programs {
			// Include programs that overlap with the time range
			if prog.Stop.After(start) && prog.Start.Before(end) {
				channelPrograms = append(channelPrograms, prog)
			}
		}

		result[channelID] = channelPrograms
	}

	return result
}

// GetChannelSchedule returns the full day schedule for a channel.
func (s *Service) GetChannelSchedule(channelID string, date time.Time) []models.EPGProgram {
	// Get start and end of the day in UTC
	year, month, day := date.Date()
	start := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)

	return s.GetSchedule(channelID, start, end)
}

// findProgramsByChannelMatch tries to match a channel ID using various strategies.
func (s *Service) findProgramsByChannelMatch(channelID string) []models.EPGProgram {
	normalizedInput := normalizeChannelID(channelID)

	// O(1): normalized-ID and normalized-name indexes, built once whenever the schedule is
	// (re)assigned (rebuildScheduleIndexLocked) instead of scanned per call.
	if epgChannelID, ok := s.normalizedIDIndex[normalizedInput]; ok {
		return s.schedule.Programs[epgChannelID]
	}
	if epgChannelID, ok := s.exactNameIndex[exactChannelName(channelID)]; ok {
		return s.schedule.Programs[epgChannelID]
	}
	if epgChannelID, ok := s.normalizedNameIndex[normalizedInput]; ok {
		return s.schedule.Programs[epgChannelID]
	}

	// No substring fallback: with numeric tvg-ids (Dispatcharr's default) "12" contains
	// "1", so a whole category bound to the first guide channels' programmes.
	return nil
}

// normalizeChannelID normalizes a channel ID/name for comparison.
func normalizeChannelID(s string) string {
	// Convert to lowercase
	s = strings.ToLower(s)
	// Remove common suffixes (with or without space)
	suffixes := []string{" hd", " sd", " fhd", " uhd", " 4k", "hd", "sd", "fhd", "uhd", "4k"}
	for _, suffix := range suffixes {
		s = strings.TrimSuffix(s, suffix)
	}
	// Remove country prefixes like "us |", "uk |", "ca -" etc
	s = countryPrefixRegex.ReplaceAllString(s, "")
	// Remove trailing country codes like .us, .uk, .ca
	s = countrySuffixRegex.ReplaceAllString(s, "")
	// Remove special characters and spaces
	return nonAlphaNumRegex.ReplaceAllString(s, "")
}

// GetAllChannels returns all EPG channels.
func (s *Service) GetAllChannels() map[string]models.EPGChannel {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Return a copy to avoid concurrent modification
	result := make(map[string]models.EPGChannel, len(s.schedule.Channels))
	for k, v := range s.schedule.Channels {
		result[k] = v
	}
	return result
}

// ChannelIcons returns guide icons keyed by the requested channel IDs. Lookup
// follows the guide's own matching (exact ID, then unambiguous normalized ID or
// display-name alias), so tuner lineups keyed by callsign get their station logo.
func (s *Service) ChannelIcons(channelIDs []string) map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make(map[string]string)
	for _, channelID := range channelIDs {
		epgChannelID := strings.ToLower(channelID)
		if _, ok := s.schedule.Channels[epgChannelID]; !ok {
			key := normalizeChannelID(channelID)
			if matched, ok := s.normalizedIDIndex[key]; ok {
				epgChannelID = matched
			} else if matched, ok := s.exactNameIndex[exactChannelName(channelID)]; ok {
				epgChannelID = matched
			} else if matched, ok := s.normalizedNameIndex[key]; ok {
				epgChannelID = matched
			}
		}
		if icon := strings.TrimSpace(s.schedule.Channels[epgChannelID].Icon); icon != "" {
			result[channelID] = icon
		}
	}
	return result
}

// saveToDisk persists the EPG data to disk.
func (s *Service) saveToDisk() error {
	cacheDir := filepath.Join(s.storageDir, "epg")
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return fmt.Errorf("create cache directory: %w", err)
	}

	cachePath := filepath.Join(cacheDir, epgCacheFile)
	tmpPath := cachePath + ".tmp"

	// Stream-encode straight to the file instead of building the whole
	// (100+ MB) JSON document in memory first.
	f, err := os.Create(tmpPath)
	if err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	w := bufio.NewWriterSize(f, 1<<20)
	s.mu.RLock()
	err = json.NewEncoder(w).Encode(s.schedule)
	s.mu.RUnlock()
	if err == nil {
		err = w.Flush()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("marshal EPG data: %w", err)
	}

	if err := os.Rename(tmpPath, cachePath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename temp file: %w", err)
	}

	return nil
}

// readFromDisk loads EPG data without mutating the active schedule.
func (s *Service) readFromDisk() (*models.EPGSchedule, error) {
	cachePath := filepath.Join(s.storageDir, "epg", epgCacheFile)

	// Stream-decode: the cache can exceed 100 MB, and reading it whole doubled
	// peak memory during startup.
	f, err := os.Open(cachePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var schedule models.EPGSchedule
	if err := json.NewDecoder(bufio.NewReaderSize(f, 1<<20)).Decode(&schedule); err != nil {
		return nil, fmt.Errorf("unmarshal EPG data: %w", err)
	}
	compactSchedule(&schedule)
	return &schedule, nil
}

// IsEnabled returns whether EPG is enabled in settings.
func (s *Service) IsEnabled() bool {
	settings, err := s.cfgManager.Load()
	if err != nil {
		return false
	}
	return isEPGRefreshEnabled(settings) || len(s.hdHomeRunSources(settings)) > 0
}
