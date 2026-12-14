package filter

import (
	"fmt"
	"strings"
	"unicode"

	"novastream/utils/parsett"
)

func containsDigit(value string) bool {
	for _, r := range value {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func candidateContainsParsedScore(candidate, parsedTitle string) float64 {
	score := containmentScoreWithBoundaryCheck(candidate, parsedTitle)
	if score == 0 {
		return 0
	}
	if isSubstantialTitleSubset(candidate, parsedTitle) {
		return score
	}
	return 0
}

func isSubstantialTitleSubset(candidate, parsedTitle string) bool {
	if candidate == parsedTitle {
		return true
	}

	candidateWords := strings.Fields(candidate)
	parsedWords := strings.Fields(parsedTitle)
	if len(candidateWords) == 0 || len(parsedWords) == 0 {
		return false
	}

	// A single word that is only part of a longer expected title is too ambiguous.
	if len(parsedWords) == 1 && len(candidateWords) > 1 {
		return false
	}

	ratio := float64(len(parsedTitle)) / float64(len(candidate))
	return ratio >= 0.60
}

// containmentScoreWithBoundaryCheck checks word boundaries and returns a containment score.
func containmentScoreWithBoundaryCheck(longer, shorter string) float64 {
	idx := strings.Index(longer, shorter)
	if idx == -1 {
		return 0
	}

	// Check start boundary
	validStart := idx == 0 || longer[idx-1] == ' '
	// Check end boundary
	endIdx := idx + len(shorter)
	validEnd := endIdx == len(longer) || longer[endIdx] == ' '

	if !validStart || !validEnd {
		return 0
	}

	ratio := float64(len(shorter)) / float64(len(longer))

	if len(shorter) <= 3 && ratio < 0.2 {
		return 0.92
	}

	return 0.90 + (ratio * 0.10)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// getPackEpisodeCount gets the number of episodes in a pack using the resolver.
// Priority: 1) Use resolver for accurate count, 2) Use legacy totalSeriesEpisodes,
// 3) Estimate from seasons array, 4) Return 0 if no information available.
const defaultEpisodesPerSeason = 13 // Fallback estimate for most TV shows

func getPackEpisodeCount(seasons []int, isCompletePack bool, resolver EpisodeCountResolver, legacyTotal int) int {
	// Priority 1: Use resolver for accurate metadata-based counts
	if resolver != nil {
		if isCompletePack && len(seasons) == 0 {
			// Complete pack with no season info - get total series episodes
			if total := resolver.GetTotalSeriesEpisodes(); total > 0 {
				return total
			}
		} else if len(seasons) > 0 {
			// Pack with specific seasons - get episodes for those seasons
			if count := resolver.GetEpisodesForSeasons(seasons); count > 0 {
				return count
			}
		}
	}

	// Priority 2: Use legacy total if provided (backwards compatibility)
	if legacyTotal > 0 {
		return legacyTotal
	}

	// Priority 3: Estimate from seasons array
	if len(seasons) > 0 {
		return len(seasons) * defaultEpisodesPerSeason
	}

	// No information available - return 0 to signal unknown
	return 0
}

// Deprecated: use getPackEpisodeCount instead
func estimatePackEpisodeCount(seasons []int, totalSeriesEpisodes int) int {
	return getPackEpisodeCount(seasons, len(seasons) == 0, nil, totalSeriesEpisodes)
}

// minUnverifiedPackEpisodes is the smallest episode range accepted as a season
// pack when metadata cannot confirm the season's episode count.
const minUnverifiedPackEpisodes = 3

// shouldRejectNonSeasonPack rejects releases that cannot supply a whole season:
// single episodes, dated daily episodes, and episode ranges that do not cover
// the target season. Episode-less season/complete packs pass; their season was
// already validated by shouldRejectByTargetEpisode.
func shouldRejectNonSeasonPack(parsed *parsett.ParsedTitle, isCompletePack, hasDailyDate bool, opts Options) (bool, string) {
	if parsed == nil {
		return false, ""
	}
	if hasDailyDate {
		return true, "dated episode release is not a season pack"
	}
	if isCompletePack || len(parsed.Episodes) == 0 {
		return false, ""
	}
	if len(parsed.Episodes) == 1 {
		return true, fmt.Sprintf("single episode E%02d is not a season pack", parsed.Episodes[0])
	}

	minEp, maxEp := parsed.Episodes[0], parsed.Episodes[0]
	for _, ep := range parsed.Episodes {
		if ep < minEp {
			minEp = ep
		}
		if ep > maxEp {
			maxEp = ep
		}
	}
	expected := 0
	if opts.EpisodeResolver != nil && opts.TargetSeason > 0 {
		expected = opts.EpisodeResolver.GetEpisodesForSeasons([]int{opts.TargetSeason})
	}
	if expected > 0 {
		if minEp <= 1 && maxEp >= expected {
			return false, ""
		}
		return true, fmt.Sprintf("episode range E%02d-E%02d does not cover the %d-episode season", minEp, maxEp, expected)
	}
	if minEp <= 1 && len(parsed.Episodes) >= minUnverifiedPackEpisodes {
		return false, ""
	}
	return true, fmt.Sprintf("episode range E%02d-E%02d is not a season pack", minEp, maxEp)
}

// shouldRejectByTargetEpisode checks if a result should be rejected based on target episode info.
// Returns (shouldReject, reason) where reason explains why the result was rejected.
func shouldRejectByTargetEpisode(rawTitle string, parsed *parsett.ParsedTitle, opts Options) (bool, string) {
	if parsed == nil {
		return false, ""
	}
	hasTargetSeason := opts.TargetSeason > 0 || (opts.TargetSeason == 0 && opts.TargetEpisode > 0)

	// Case 1: Season pack(s) - reject if none of the seasons match the target
	// A season pack has seasons but no specific episodes
	isSeasonPack := len(parsed.Seasons) > 0 && len(parsed.Episodes) == 0

	if isSeasonPack && hasTargetSeason {
		// Check if target season is in the pack's seasons
		targetInPack := false
		for _, s := range parsed.Seasons {
			if s == opts.TargetSeason {
				targetInPack = true
				break
			}
		}
		if !targetInPack {
			return true, fmt.Sprintf("season pack contains seasons %v but target is S%02d", parsed.Seasons, opts.TargetSeason)
		}
	}

	// Case 2: Single episode or episode range - check season and episode match
	// This handles S01E01 style releases and fansub absolute releases
	hasEpisodes := len(parsed.Episodes) > 0
	hasSeason := len(parsed.Seasons) > 0

	if hasEpisodes {
		// Detect anime absolute format only for titles identified as anime. Long-running
		// non-anime series can also have high seasonal and absolute episode numbers.
		isAnimeAbsoluteFormat := false
		if opts.IsAnime && !hasSeason {
			// Fansub style: "[SubsPlease] Anime - 1153 (1080p)" - no season, just episode
			isAnimeAbsoluteFormat = true
		} else if opts.IsAnime && len(parsed.Seasons) == 1 && (parsed.Seasons[0] == 1 || opts.TargetAbsoluteEpisode > 0) {
			// SxxE#### style - check if episode number suggests absolute (> typical season length).
			// Some indexers normalize long-running anime absolute releases as S01E1161,
			// while others use the current TVDB season as S23E1161. Only treat these
			// as absolute when a target absolute episode is available.
			for _, ep := range parsed.Episodes {
				if ep > 100 {
					isAnimeAbsoluteFormat = true
					break
				}
			}
		}

		if isAnimeAbsoluteFormat && opts.TargetAbsoluteEpisode > 0 {
			// For anime absolute format, check if any episode matches the target absolute
			hasMatchingEpisode := false
			for _, ep := range parsed.Episodes {
				if ep == opts.TargetAbsoluteEpisode {
					hasMatchingEpisode = true
					break
				}
			}
			if !hasMatchingEpisode {
				// Check if it's a range that includes the target
				if len(parsed.Episodes) > 1 {
					minEp, maxEp := parsed.Episodes[0], parsed.Episodes[0]
					for _, ep := range parsed.Episodes {
						if ep < minEp {
							minEp = ep
						}
						if ep > maxEp {
							maxEp = ep
						}
					}
					if opts.TargetAbsoluteEpisode >= minEp && opts.TargetAbsoluteEpisode <= maxEp {
						hasMatchingEpisode = true
					}
				}
			}
			if !hasMatchingEpisode {
				return true, fmt.Sprintf("anime episode %v does not match target absolute episode %d", parsed.Episodes, opts.TargetAbsoluteEpisode)
			}
		} else if !isAnimeAbsoluteFormat && hasSeason && hasTargetSeason {
			// Standard seasonal release - check season then episode
			seasonMatch := false
			for _, s := range parsed.Seasons {
				if s == opts.TargetSeason {
					seasonMatch = true
					break
				}
			}
			if !seasonMatch {
				return true, fmt.Sprintf("episode is from season(s) %v but target is S%02d", parsed.Seasons, opts.TargetSeason)
			}
			// Also reject if the result has a specific episode that doesn't match the target.
			// Skip only when parsett has double-parsed a season-only title as an episode
			// (e.g. "[SubsPlease] One Piece - Season 22 [1080p]" → Seasons=[22], Episodes=[22]).
			// An explicit S67E067 title also has equal season/episode values and must still
			// be checked against the requested episode.
			if opts.TargetEpisode > 0 {
				episodeIsSeason := len(parsed.Episodes) == 1 && len(parsed.Seasons) == 1 &&
					parsed.Episodes[0] == parsed.Seasons[0] && !explicitEpisodePattern.MatchString(rawTitle)
				if !episodeIsSeason && !episodeMatchesTarget(parsed.Episodes, opts.TargetEpisode) {
					return true, fmt.Sprintf("episode %v does not match target S%02dE%02d", parsed.Episodes, opts.TargetSeason, opts.TargetEpisode)
				}
			}
		} else if isAnimeAbsoluteFormat && opts.TargetAbsoluteEpisode == 0 && opts.TargetEpisode > 0 && hasSeason {
			// High episode number on S01 but not an anime title (TargetAbsoluteEpisode not set).
			// e.g. Antigang S01E112 when we want S01E111 — still need season+episode checks.
			if opts.TargetSeason > 0 {
				seasonMatch := false
				for _, s := range parsed.Seasons {
					if s == opts.TargetSeason {
						seasonMatch = true
						break
					}
				}
				if !seasonMatch {
					return true, fmt.Sprintf("episode is from season(s) %v but target is S%02d", parsed.Seasons, opts.TargetSeason)
				}
			}
			if !episodeMatchesTarget(parsed.Episodes, opts.TargetEpisode) {
				return true, fmt.Sprintf("episode %v does not match target S%02dE%02d", parsed.Episodes, opts.TargetSeason, opts.TargetEpisode)
			}
		}
	}

	// Case 3: Absolute episode filtering for season packs
	// If we have a target absolute episode and an episode resolver, we can check
	// if a season pack could possibly contain the target absolute episode
	if opts.TargetAbsoluteEpisode > 0 && opts.EpisodeResolver != nil && isSeasonPack {
		// Calculate the absolute episode range for the seasons in this pack
		minAbsolute, maxAbsolute := getAbsoluteEpisodeRange(parsed.Seasons, opts.EpisodeResolver)

		if maxAbsolute > 0 && opts.TargetAbsoluteEpisode > maxAbsolute {
			return true, fmt.Sprintf("season pack (seasons %v) contains absolute episodes %d-%d but target is absolute %d",
				parsed.Seasons, minAbsolute, maxAbsolute, opts.TargetAbsoluteEpisode)
		}
		if minAbsolute > 0 && opts.TargetAbsoluteEpisode < minAbsolute {
			return true, fmt.Sprintf("season pack (seasons %v) contains absolute episodes %d-%d but target is absolute %d",
				parsed.Seasons, minAbsolute, maxAbsolute, opts.TargetAbsoluteEpisode)
		}
	}

	return false, ""
}

// episodeMatchesTarget checks whether the target episode is present in episodes
// (exact match) or falls within the range when there are multiple episodes (multi-ep file).
func episodeMatchesTarget(episodes []int, target int) bool {
	for _, ep := range episodes {
		if ep == target {
			return true
		}
	}
	if len(episodes) > 1 {
		minEp, maxEp := episodes[0], episodes[0]
		for _, ep := range episodes {
			if ep < minEp {
				minEp = ep
			}
			if ep > maxEp {
				maxEp = ep
			}
		}
		if target >= minEp && target <= maxEp {
			return true
		}
	}
	return false
}

// getAbsoluteEpisodeRange calculates the absolute episode range for given seasons.
// Returns (minAbsolute, maxAbsolute). Returns (0, 0) if calculation is not possible.
func getAbsoluteEpisodeRange(seasons []int, resolver EpisodeCountResolver) (int, int) {
	if resolver == nil || len(seasons) == 0 {
		return 0, 0
	}

	// We need the episode resolver to be a SeriesEpisodeResolver to access per-season counts
	ser, ok := resolver.(*SeriesEpisodeResolver)
	if !ok || ser == nil || ser.SeasonEpisodeCounts == nil {
		return 0, 0
	}

	// Find min and max season in the pack
	minSeason, maxSeason := seasons[0], seasons[0]
	for _, s := range seasons {
		if s < minSeason {
			minSeason = s
		}
		if s > maxSeason {
			maxSeason = s
		}
	}

	// Calculate absolute episode numbers
	// minAbsolute = sum of episodes in seasons 1 to (minSeason-1) + 1
	// maxAbsolute = sum of episodes in seasons 1 to maxSeason
	minAbsolute := 1
	for s := 1; s < minSeason; s++ {
		if count, ok := ser.SeasonEpisodeCounts[s]; ok {
			minAbsolute += count
		}
	}

	maxAbsolute := 0
	for s := 1; s <= maxSeason; s++ {
		if count, ok := ser.SeasonEpisodeCounts[s]; ok {
			maxAbsolute += count
		}
	}

	return minAbsolute, maxAbsolute
}
