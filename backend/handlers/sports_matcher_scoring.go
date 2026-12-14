package handlers

import (
	"math"
	"sort"
	"strings"
	"unicode"

	"novastream/models"
)

func scoreMatchupSegment(target string, home, away sportsTeamIdentity) sportsEvidence {
	if unknownSportsParticipant(home.name) || unknownSportsParticipant(away.name) {
		return sportsEvidence{}
	}
	type matchupVariant struct {
		home   []string
		away   []string
		score  float64
		reason string
	}
	variants := []matchupVariant{
		{sportsTokens(home.name), sportsTokens(away.name), 0.98, "Both full team names"},
		{sportsTokens(home.nickname), sportsTokens(away.nickname), 0.9, "Both team nicknames"},
		{sportsTokens(home.location), sportsTokens(away.location), 0.86, "Both team locations"},
		{sportsTokens(home.location), sportsTokens(away.nickname), 0.84, "Location and opponent nickname"},
		{sportsTokens(home.nickname), sportsTokens(away.location), 0.84, "Nickname and opponent location"},
	}
	// Abbreviations require an explicit matchup marker and distinct whole tokens.
	homeAbbr, awayAbbr := sportsTokens(home.abbreviation), sportsTokens(away.abbreviation)
	if containsMatchupMarker(target) {
		if len(homeAbbr) == 1 && len(homeAbbr[0]) >= 2 {
			variants = append(variants, matchupVariant{homeAbbr, sportsTokens(away.nickname), 0.86, "Team abbreviation and opponent nickname"})
		}
		if len(awayAbbr) == 1 && len(awayAbbr[0]) >= 2 {
			variants = append(variants, matchupVariant{sportsTokens(home.nickname), awayAbbr, 0.86, "Team nickname and opponent abbreviation"})
		}
		if len(homeAbbr) == 1 && len(awayAbbr) == 1 && len(homeAbbr[0]) >= 2 && len(awayAbbr[0]) >= 2 && homeAbbr[0] != awayAbbr[0] {
			variants = append(variants, matchupVariant{homeAbbr, awayAbbr, 0.86, "Both team abbreviations"})
		}
	}
	for _, variant := range variants {
		if len(variant.home) == 0 || len(variant.away) == 0 {
			continue
		}
		if containsAllTokens(target, variant.home) && containsAllTokens(target, variant.away) {
			score := variant.score
			if containsMatchupMarker(target) {
				score = math.Min(1, score+0.04)
			}
			return sportsEvidence{
				score: score, reason: variant.reason,
				terms: append(append([]string{}, variant.home...), variant.away...), on: "matchup-name",
			}
		}
	}

	homeScore := scoreTextForTeam(target, home, false)
	awayScore := scoreTextForTeam(target, away, false)
	if homeScore.score > 0 && awayScore.score > 0 {
		score := math.Min(homeScore.score, awayScore.score)
		if containsMatchupMarker(target) {
			score = math.Min(1, score+0.08)
		}
		return sportsEvidence{
			score:  score,
			reason: "Both teams in matchup",
			terms:  append(append([]string{}, homeScore.terms...), awayScore.terms...),
			on:     "matchup-name",
		}
	}
	// A dedicated team channel is plausible; an explicit matchup with a different
	// opponent is not evidence for this event.
	if containsMatchupMarker(target) || home.league == "atp" || home.league == "wta" {
		return scoreFuzzySportsMatchup(target, home, away)
	}

	if homeScore.score >= awayScore.score && homeScore.score > 0 {
		homeScore.score = math.Min(homeScore.score, 0.74)
		homeScore.on = "team-name"
		return homeScore
	}
	if awayScore.score > 0 {
		awayScore.score = math.Min(awayScore.score, 0.74)
		awayScore.on = "team-name"
		return awayScore
	}
	return sportsEvidence{}
}

func scoreMatchupText(target string, home, away sportsTeamIdentity) sportsEvidence {
	best := sportsEvidence{}
	for _, segment := range sportsMatchSegments(target) {
		candidate := scoreMatchupSegment(segment, home, away)
		if candidate.score > best.score {
			best = candidate
		}
	}
	best.lifecycle = sportsLifecycle(target)
	return best
}

// Guide titles and descriptions are arbitrary prose: one team token (especially
// CAR, NO or a nickname like Panthers) does not identify the scheduled game.
// Keep the dedicated-team fallback for channel names, but require both opponents
// together in a single guide segment. Evaluate each segment before choosing the
// best evidence so a single-team segment cannot mask a valid fuzzy matchup.
func scoreSportsProgramMatchup(target string, home, away sportsTeamIdentity) sportsEvidence {
	best := sportsEvidence{}
	for _, segment := range sportsMatchSegments(target) {
		candidate := scoreMatchupSegment(segment, home, away)
		if candidate.on == "matchup-name" && candidate.score > best.score {
			best = candidate
		}
	}
	return best
}

func canonicalBroadcastVariants(value string) [][]string {
	normed := normalizeSportsText(value)
	canonical := normed
	for key, values := range broadcastAliases {
		if key == normed {
			canonical = key
			break
		}
		for _, alias := range values {
			if normalizeSportsText(alias) == normed {
				canonical = key
				break
			}
		}
	}
	aliases := append([]string{}, broadcastAliases[canonical]...)
	if len(aliases) == 0 {
		aliases = []string{value}
	}
	if strings.HasSuffix(normed, " tv") {
		aliases = append(aliases, normed, strings.ReplaceAll(normed, " ", ""))
	}
	seen := make(map[string]struct{})
	var variants [][]string
	for _, alias := range aliases {
		tokens := sportsTokens(alias)
		key := strings.Join(tokens, " ")
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		variants = append(variants, tokens)
	}
	return variants
}

func scoreBroadcastText(target, broadcast string) sportsEvidence {
	lifecycle := sportsLifecycle(target)
	if lifecycle == sportsLifecycleEnded {
		return sportsEvidence{lifecycle: lifecycle}
	}
	normTarget := normalizeSportsText(target)
	best := sportsEvidence{}
	for _, tokens := range canonicalBroadcastVariants(broadcast) {
		if !containsAllTokens(target, tokens) {
			continue
		}
		extraCount := len(meaningfulExtraTokens(target, tokens))
		score := 0.76
		if normTarget == strings.Join(tokens, " ") {
			score = 0.98
		} else if extraCount == 0 {
			score = 0.94
		} else if extraCount == 1 {
			score = 0.86
		} else if extraCount >= 3 {
			score = 0.62
		}
		if hasNegativeSportsLabel(target) {
			score -= 0.18
		}
		if score > best.score {
			reason := broadcast + " channel name"
			if score >= 0.88 {
				reason = "Exact " + broadcast + " network"
			}
			best = sportsEvidence{score: score, reason: reason, terms: tokens, on: "broadcast", lifecycle: lifecycle}
		}
	}
	return best
}

func explicitChannelQueryMatches(channel LiveChannel, query string) bool {
	tokens := sportsTokens(query)
	return containsAllTokens(channel.Name, tokens) || containsAllTokens(channel.TvgName, tokens) || containsAllTokens(channel.TvgID, tokens)
}

func channelCandidateFromEvidence(channel LiveChannel, evidence sportsEvidence) models.SportsChannelCandidate {
	score := roundSportsConfidence(evidence.score)
	return models.SportsChannelCandidate{
		ChannelID: channel.ID, ChannelName: channel.Name, ChannelURL: channel.URL,
		ChannelLogo: channel.Logo, ChannelTvgID: channel.TvgID, SourceID: channel.SourceID,
		SourceName: channel.SourceName, Group: channel.Group, Confidence: score,
		ConfidenceTier: confidenceTier(score), MatchReason: evidence.reason, MatchedTerms: evidence.terms,
	}
}

func rankTeamChannelCandidates(team models.SportsTeamRecord, channels []LiveChannel, query string, limit int) []models.SportsChannelCandidate {
	identity := identityFromRecord(team)
	explicit := strings.TrimSpace(query) != ""
	results := make([]models.SportsChannelCandidate, 0)
	for _, channel := range channels {
		ended := sportsLifecycle(channel.Name) == sportsLifecycleEnded || sportsLifecycle(channel.TvgName) == sportsLifecycleEnded
		if ended && !explicit {
			continue
		}
		if explicit && !explicitChannelQueryMatches(channel, query) {
			continue
		}
		evidence := scoreTextForTeam(channel.Name, identity, true)
		if evidence.score <= 0 && channel.TvgName != "" {
			evidence = scoreTextForTeam(channel.TvgName, identity, true)
		}
		if evidence.score <= 0 && !explicit {
			continue
		}
		if evidence.score <= 0 {
			evidence = sportsEvidence{score: 0, reason: "Manual text match", terms: sportsTokens(query), team: team.Name}
		}
		if ended {
			evidence.score = math.Min(evidence.score, 0.2)
			evidence.reason = "Ended/offline feed"
			evidence.lifecycle = sportsLifecycleEnded
		}
		results = append(results, channelCandidateFromEvidence(channel, evidence))
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Confidence != results[j].Confidence {
			return results[i].Confidence > results[j].Confidence
		}
		if results[i].ChannelName != results[j].ChannelName {
			return strings.ToLower(results[i].ChannelName) < strings.ToLower(results[j].ChannelName)
		}
		return results[i].SourceName < results[j].SourceName
	})
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results
}

func sortSportsStreamMatches(matches []models.SportsStreamMatch) {
	for i := range matches {
		matches[i].ReportedQuality = reportedSportsQuality(matches[i].ChannelName)
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Confidence != matches[j].Confidence {
			return matches[i].Confidence > matches[j].Confidence
		}
		if order := compareSportsQuality(matches[i].ReportedQuality, matches[j].ReportedQuality); order != 0 {
			return order < 0
		}
		if matches[i].ChannelName != matches[j].ChannelName {
			return strings.ToLower(matches[i].ChannelName) < strings.ToLower(matches[j].ChannelName)
		}
		return matches[i].SourceName < matches[j].SourceName
	})
}

func canonicalSportsGroupKey(match models.SportsStreamMatch) string {
	value := match.ChannelName
	if match.ProgramTitle != "" {
		value = match.ProgramTitle
	}
	segments := sportsMatchSegments(value)
	if len(segments) > 0 {
		value = strings.Join(segments, " ")
	}
	kept := make([]string, 0)
	for _, token := range sportsTokens(value) {
		if _, noise := sportsNoiseTokens[token]; noise {
			continue
		}
		kept = append(kept, token)
	}
	key := strings.Join(kept, " ")
	if key == "" {
		key = normalizeSportsText(match.ChannelName)
	}
	if key == "" {
		key = match.SourceID + ":" + match.ChannelID
	}
	return key
}

// buildSportsStreamGroups removes exact duplicate stream identities, then collapses
// equivalent display/program titles while retaining distinct feeds as alternatives.
func buildSportsStreamGroups(matches []models.SportsStreamMatch) ([]models.SportsStreamMatch, []models.SportsStreamGroup) {
	unique := make([]models.SportsStreamMatch, 0, len(matches))
	seen := make(map[string]struct{})
	for _, match := range matches {
		identity := strings.TrimSpace(match.ChannelURL)
		if identity == "" {
			identity = match.SourceID + ":" + match.ChannelID
		}
		if _, exists := seen[identity]; exists {
			continue
		}
		seen[identity] = struct{}{}
		unique = append(unique, match)
	}

	groups := make([]models.SportsStreamGroup, 0)
	byKey := make(map[string]int)
	for _, match := range unique {
		key := canonicalSportsGroupKey(match)
		// A possible feed must never inherit a strong group's confidence or auto-play eligibility.
		if match.ConfidenceTier != "strong" {
			key += ":possible"
		}
		if index, exists := byKey[key]; exists {
			groups[index].Alternatives = append(groups[index].Alternatives, match)
			groups[index].FeedCount++
			continue
		}
		byKey[key] = len(groups)
		display := match.ProgramTitle
		if display == "" {
			display = match.ChannelName
		}
		groups = append(groups, models.SportsStreamGroup{
			GroupKey: key, DisplayName: display, Confidence: match.Confidence,
			ConfidenceTier: match.ConfidenceTier, MatchReason: match.MatchReason,
			FeedCount: 1, Primary: match, Alternatives: []models.SportsStreamMatch{},
		})
	}
	return unique, groups
}

var sportsMonthTokens = map[string]struct{}{
	"jan": {}, "january": {}, "feb": {}, "february": {}, "mar": {}, "march": {},
	"apr": {}, "april": {}, "may": {}, "jun": {}, "june": {}, "jul": {}, "july": {},
	"aug": {}, "august": {}, "sep": {}, "sept": {}, "september": {}, "oct": {}, "october": {},
	"nov": {}, "november": {}, "dec": {}, "december": {},
}

func hasDatedSportsLabel(value string) bool {
	for _, token := range sportsTokens(value) {
		if _, month := sportsMonthTokens[token]; month {
			return true
		}
		if len(token) == 8 || len(token) == 6 || len(token) == 4 {
			allDigits := true
			for _, r := range token {
				if !unicode.IsDigit(r) {
					allDigits = false
					break
				}
			}
			if allDigits && len(token) >= 4 {
				return true
			}
		}
	}
	return false
}

func isPermanentAutoLinkChannel(channel LiveChannel) bool {
	for _, value := range []string{channel.Name, channel.TvgName} {
		if sportsLifecycle(value) != "" || containsMatchupMarker(value) || hasNegativeSportsLabel(value) || hasDatedSportsLabel(value) {
			return false
		}
	}
	return true
}

// buildChannelKeyIndex is hoisted out of autoLinkCandidatesForTeam by its caller
// (evaluateSportsAutoLinks) and built once per request rather than once per team - a
// league's auto-link preview calls autoLinkCandidatesForTeam once per team (e.g. 30x for
// MLB), and rebuilding a channels-sized map on every call was pure wasted work at large
// playlist sizes.
func buildChannelKeyIndex(channels []LiveChannel) map[string]LiveChannel {
	index := make(map[string]LiveChannel, len(channels))
	for _, channel := range channels {
		index[channel.SourceID+":"+channel.ID] = channel
	}
	return index
}

func autoLinkCandidatesForTeam(team models.SportsTeamRecord, channels []LiveChannel, channelByKey map[string]LiveChannel) []models.SportsChannelCandidate {
	ranked := rankTeamChannelCandidates(team, channels, "", 0)
	results := make([]models.SportsChannelCandidate, 0, len(ranked))
	seenBrands := make(map[string]struct{})
	for _, candidate := range ranked {
		channel, ok := channelByKey[candidate.SourceID+":"+candidate.ChannelID]
		if !ok || !isPermanentAutoLinkChannel(channel) {
			continue
		}
		if candidate.MatchReason == "Team location only" || candidate.MatchReason == "Manual text match" {
			continue
		}
		brand := normalizeSportsText(candidate.ChannelName)
		if brand == "" {
			brand = candidate.SourceID + ":" + candidate.ChannelID
		}
		if _, exists := seenBrands[brand]; exists {
			continue
		}
		seenBrands[brand] = struct{}{}
		results = append(results, candidate)
	}
	return results
}

// PPV and series can describe live sports; exclude only explicit non-live content here.
func hasNonLiveSportsLabel(value string) bool {
	// Nuvio uses a rewind prefix for replay catalog entries without the word Replay.
	if strings.HasPrefix(strings.TrimSpace(value), "⏪") {
		return true
	}
	for token := range tokenSet(value) {
		switch token {
		case "replay", "archive", "classic", "movie", "movies", "ondemand", "vod":
			return true
		}
	}
	return false
}
