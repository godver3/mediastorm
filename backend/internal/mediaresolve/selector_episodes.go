package mediaresolve

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// CandidateMatchesEpisode checks if the candidate label contains the target SXXEXX code.
//
// In a path the innermost part that names an episode counts: a file says more
// than its folder. A folder that names the target counts too, for files that
// are numbered differently than their release, unless it names a range.
func CandidateMatchesEpisode(candidateLabel string, target EpisodeCode) bool {
	own, folder := labelNamesEpisode(candidateLabel, target)
	return own || folder || fileCovers(candidateLabel, target)
}

// labelNamesEpisode reports whether the innermost part of a path that names an
// episode names target, or else a folder around it does.
func labelNamesEpisode(candidateLabel string, target EpisodeCode) (own, folder bool) {
	if own, folder = labelHasCode(candidateLabel, target); own {
		return true, false
	}

	// If standard SXXEXX didn't match, try alternative patterns
	// assuming the target season (useful for season packs).
	// BUT only for season 1 - for higher seasons, the episode number alone
	// is ambiguous (e.g., "- 01" in a multi-season pack is likely S01E01, not S02E01).
	// For season 2+, require explicit S##E## match or use absolute episode matching.
	if target.Season == 1 {
		// Before trying bare episode matching, check if the candidate has an
		// explicit season indicator (e.g., "Season 02" in path) that differs
		// from the target season. This prevents matching Season 2 files when
		// looking for S01E02 in a multi-season batch torrent.
		if seasonMatches := seasonIndicatorPattern.FindAllStringSubmatch(candidateLabel, -1); len(seasonMatches) > 0 {
			lastMatch := seasonMatches[len(seasonMatches)-1]
			if len(lastMatch) == 2 {
				if fileSeason, err := strconv.Atoi(lastMatch[1]); err == nil && fileSeason != target.Season {
					return false, folder
				}
			}
		}

		bareOwn, _ := pathNames(candidateLabel, target.Episode, innerNumber(plainNumber(candidateLabel, numberBesideCode(candidateLabel, parseEpisodeNumber))))
		// For a file with another number, a folder has to be clearer than
		// "Staffel 1".
		absoluteOwn, absoluteFolder := pathNames(candidateLabel, target.Episode, innerNumber(plainNumber(candidateLabel, numberBesideCode(candidateLabel, parseClearEpisodeNumber))))
		return bareOwn, folder || absoluteOwn || absoluteFolder
	}

	return false, folder
}

// labelHasCode is labelNamesEpisode for codes such as S01E02 only.
func labelHasCode(label string, target EpisodeCode) (own, folder bool) {

	return pathNames(label, target, func(part string) (EpisodeCode, bool) {
		season, episode, ok := parseEpisodeFromString(part)
		return EpisodeCode{Season: season, Episode: episode}, ok
	})
}

// EpisodeLabel returns a label for the episode that a file or archive holds as
// far as its path says, or "" if it says nothing. The labels of two paths differ
// if they name different episodes; how an episode is numbered does not matter.
func EpisodeLabel(filePath string) string {
	if season, episode, ok := parseEpisodeFromString(filePath); ok {
		return fmt.Sprintf("s%de%d", season, episode)
	}
	parts := pathParts(filePath)
	for i := len(parts) - 1; i >= 0; i-- {
		if year, month, day, ok := ParseDailyDate(parts[i]); ok {
			return fmt.Sprintf("%d-%d-%d", year, month, day)
		}
		if episode, ok := ParseAbsoluteEpisodeNumber(parts[i] + " "); ok { // the number may be the last thing in it
			return fmt.Sprintf("e%d", episode)
		}
	}
	return ""
}

// findEpisodeCode returns the match of the first pattern found in value. In a
// path the file says more than its folders, whose names may cover a range of
// episodes, so the last part with a code counts.
func findEpisodeCode(value string) []string {
	parts := pathParts(value)
	for i := len(parts) - 1; i >= 0; i-- {
		for _, pattern := range []*regexp.Regexp{episodeCodePattern, localizedEpisodeCodePattern, separatedEpisodeCodePattern} {
			if matches := pattern.FindStringSubmatch(parts[i]); len(matches) == 3 {
				return matches
			}
		}
	}
	return nil
}

func parseEpisodeFromString(value string) (int, int, bool) {
	matches := findEpisodeCode(value)
	if matches == nil {
		return 0, 0, false
	}

	season, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0, 0, false
	}

	episode, err := strconv.Atoi(matches[2])
	if err != nil {
		return 0, 0, false
	}

	return season, episode, true
}

// parseEpisodeNumber tries to extract just an episode number from various formats
// like "Ep. 01", "Episode 01", " - 01 - ", etc.
func parseEpisodeNumber(value string) (int, bool) {
	if strings.TrimSpace(value) == "" {
		return 0, false
	}

	// Try "Ep. XX" or "Episode XX" format first
	matches := episodeAltPattern.FindStringSubmatch(value)
	if len(matches) == 2 {
		episode, err := strconv.Atoi(matches[1])
		if err == nil && episode > 0 {
			return episode, true
		}
	}

	// Try " - XX - " format as fallback, but skip numbers preceded by "season"
	// (e.g., "Season 02 - 05.mkv" — "02" is the season number, not the episode)
	lowerValue := strings.ToLower(value)
	allLocs := episodeNumberPattern.FindAllStringSubmatchIndex(value, -1)
	for _, loc := range allLocs {
		if len(loc) < 4 {
			continue
		}
		epStr := value[loc[2]:loc[3]]
		episode, err := strconv.Atoi(epStr)
		if err != nil || episode <= 0 {
			continue
		}
		// Check if this number is preceded by "season" (case-insensitive)
		if loc[0] > 0 {
			prefix := strings.TrimRight(lowerValue[:loc[0]], " \t._-")
			if strings.HasSuffix(prefix, "season") {
				continue
			}
		}
		// Check if the trailing separator is "." followed by another digit,
		// which indicates a decimal number (e.g., "1.28") rather than an episode number.
		matchEnd := loc[1]
		if matchEnd > 0 && value[matchEnd-1] == '.' && matchEnd < len(value) && value[matchEnd] >= '0' && value[matchEnd] <= '9' {
			continue
		}
		return episode, true
	}

	return 0, false
}

// ParseAbsoluteEpisodeNumber extracts an absolute episode number from a filename.
// This is designed for anime releases that use absolute numbering (e.g., "One Piece - 1153").
// Returns the episode number and true if found, or 0 and false otherwise.
func ParseAbsoluteEpisodeNumber(value string) (int, bool) {
	if strings.TrimSpace(value) == "" || hexNamePattern.MatchString(value) {
		return 0, false
	}

	// First, identify numbers we should exclude (resolutions, years, checksums)
	excludeNums := make(map[int]bool)

	// Exclude resolution numbers (1080, 720, 480, etc.)
	for _, match := range resolutionPattern.FindAllStringSubmatch(value, -1) {
		if len(match) >= 2 {
			if n, err := strconv.Atoi(match[1]); err == nil {
				excludeNums[n] = true
			}
		}
	}

	// Exclude year numbers (2020-2029, etc.)
	for _, match := range yearPattern.FindAllStringSubmatch(value, -1) {
		if len(match) >= 2 {
			if n, err := strconv.Atoi(match[1]); err == nil {
				excludeNums[n] = true
			}
		}
	}

	// Try primary pattern: "- NNNN"
	if matches := absoluteEpisodeDashPattern.FindStringSubmatch(value); len(matches) >= 2 {
		if episode, err := strconv.Atoi(matches[1]); err == nil && episode > 0 && !excludeNums[episode] {
			return episode, true
		}
	}

	// Try secondary pattern: "Episode NNNN" or "Ep NNNN"
	if matches := absoluteEpisodeKeywordPattern.FindStringSubmatch(value); len(matches) >= 2 {
		if episode, err := strconv.Atoi(matches[1]); err == nil && episode > 0 && !excludeNums[episode] {
			return episode, true
		}
	}

	// Try standalone E## pattern (anime without season prefix)
	// Matches: " E01 ", "[E42]", "Show E01 'Title'" but NOT "S01E01"
	if matches := standaloneEpisodePattern.FindStringSubmatch(value); len(matches) >= 2 {
		if episode, err := strconv.Atoi(matches[1]); err == nil && episode > 0 && !excludeNums[episode] {
			return episode, true
		}
	}

	// Try tertiary pattern: "#NNNN"
	if matches := absoluteEpisodeHashPattern.FindStringSubmatch(value); len(matches) >= 2 {
		if episode, err := strconv.Atoi(matches[1]); err == nil && episode > 0 && !excludeNums[episode] {
			return episode, true
		}
	}

	// Try SxxENNNN pattern (anime using the absolute number in the episode field).
	if matches := seasonAbsoluteEpisodePattern.FindStringSubmatch(value); len(matches) >= 2 {
		if episode, err := strconv.Atoi(matches[1]); err == nil && episode > 0 && !excludeNums[episode] {
			return episode, true
		}
	}

	return 0, false
}

// CandidateMatchesAbsoluteEpisode checks if the candidate label contains the target absolute episode number.
// This is used for anime where episodes are numbered absolutely (e.g., episode 1153 instead of S22E68).
func CandidateMatchesAbsoluteEpisode(candidateLabel string, targetAbsoluteEpisode int) bool {
	if targetAbsoluteEpisode <= 0 {
		return false
	}

	own, folder := pathNames(candidateLabel, targetAbsoluteEpisode, numberBesideCode(candidateLabel, ParseAbsoluteEpisodeNumber))
	return own || folder
}

// ParseDailyDate extracts a date from a filename in numeric year-first or human day-month-year format.
// Returns the year, month, day and true if found, or 0, 0, 0 and false otherwise.
// This is used for shows whose releases use date-based episode naming.
func ParseDailyDate(value string) (year, month, day int, ok bool) {
	if strings.TrimSpace(value) == "" {
		return 0, 0, 0, false
	}

	matches := dailyDatePattern.FindStringSubmatch(value)
	if len(matches) == 4 {
		year, err := strconv.Atoi(matches[1])
		if err != nil || year < 1900 || year > 2100 {
			return 0, 0, 0, false
		}

		month, err = strconv.Atoi(matches[2])
		if err != nil || month < 1 || month > 12 {
			return 0, 0, 0, false
		}

		day, err = strconv.Atoi(matches[3])
		if err != nil || day < 1 || day > 31 {
			return 0, 0, 0, false
		}

		return year, month, day, true
	}

	matches = compactDailyDatePattern.FindStringSubmatch(value)
	if len(matches) == 4 {
		year, err := strconv.Atoi(matches[1])
		if err != nil {
			return 0, 0, 0, false
		}
		month, err = strconv.Atoi(matches[2])
		if err != nil {
			return 0, 0, 0, false
		}
		day, err = strconv.Atoi(matches[3])
		if err != nil {
			return 0, 0, 0, false
		}
		return year, month, day, true
	}

	matches = humanDailyDatePattern.FindStringSubmatch(value)
	if len(matches) != 4 {
		return 0, 0, 0, false
	}

	day, err := strconv.Atoi(matches[1])
	if err != nil || day < 1 || day > 31 {
		return 0, 0, 0, false
	}
	month, ok = parseEnglishMonth(matches[2])
	if !ok {
		return 0, 0, 0, false
	}
	year, err = strconv.Atoi(matches[3])
	if err != nil || year < 1900 || year > 2100 {
		return 0, 0, 0, false
	}
	return year, month, day, true
}

func parseEnglishMonth(value string) (int, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) < 3 {
		return 0, false
	}
	switch value[:3] {
	case "jan":
		return 1, true
	case "feb":
		return 2, true
	case "mar":
		return 3, true
	case "apr":
		return 4, true
	case "may":
		return 5, true
	case "jun":
		return 6, true
	case "jul":
		return 7, true
	case "aug":
		return 8, true
	case "sep":
		return 9, true
	case "oct":
		return 10, true
	case "nov":
		return 11, true
	case "dec":
		return 12, true
	default:
		return 0, false
	}
}

// DatesMatchWithTolerance checks if two dates (in YYYY-MM-DD format) are within the specified tolerance.
// Returns true if the dates are within toleranceDays of each other.
// This handles the common case where scene releases use the taping date (Jan 21)
// while TVDB uses the broadcast date (Jan 22).
func DatesMatchWithTolerance(fileDate, targetDate string, toleranceDays int) bool {
	if fileDate == "" || targetDate == "" {
		return false
	}

	// Parse file date
	fileParts := strings.Split(fileDate, "-")
	if len(fileParts) != 3 {
		return false
	}
	fileYear, err1 := strconv.Atoi(fileParts[0])
	fileMonth, err2 := strconv.Atoi(fileParts[1])
	fileDay, err3 := strconv.Atoi(fileParts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}

	// Parse target date
	targetParts := strings.Split(targetDate, "-")
	if len(targetParts) != 3 {
		return false
	}
	targetYear, err1 := strconv.Atoi(targetParts[0])
	targetMonth, err2 := strconv.Atoi(targetParts[1])
	targetDay, err3 := strconv.Atoi(targetParts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}

	// Calculate difference in days (simplified - assumes same month/year for common case)
	// For exact tolerance, we convert to day-of-year
	fileDOY := fileYear*365 + fileMonth*31 + fileDay
	targetDOY := targetYear*365 + targetMonth*31 + targetDay

	diff := fileDOY - targetDOY
	if diff < 0 {
		diff = -diff
	}

	return diff <= toleranceDays
}

// CandidateMatchesDailyDate checks if the candidate label contains a date that matches
// the target air date within the specified tolerance (typically ±1 day for daily shows).
func CandidateMatchesDailyDate(candidateLabel, targetAirDate string, toleranceDays int) bool {
	if targetAirDate == "" {
		return false
	}

	parts := pathParts(candidateLabel)
	for i := len(parts) - 1; i >= 0; i-- { // a file says more than its folder
		if year, month, day, ok := ParseDailyDate(parts[i]); ok {
			fileDate := fmt.Sprintf("%04d-%02d-%02d", year, month, day)
			return DatesMatchWithTolerance(fileDate, targetAirDate, toleranceDays)
		}
	}
	return false
}
