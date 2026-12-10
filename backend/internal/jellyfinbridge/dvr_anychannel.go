package jellyfinbridge

import (
	"strings"
	"unicode"

	"novastream/models"
	"novastream/services/recordings"
)

// The recordings service ties title rules to one channel, so "Record on all
// channels" is stored as a regex rule on every channel whose pattern matches
// the same titles a title rule would: the title's words in order, with any
// run of other characters between them, case-insensitively (the service adds
// (?i)). Words are letters and digits only, so they need no quoting.
const (
	anyChannelSep    = `[^\pL\pN]`
	anyChannelPrefix = "^" + anyChannelSep + "*"
	anyChannelSuffix = anyChannelSep + "*$"
	anyChannelJoin   = anyChannelSep + "+"
)

func titleWords(title string) []string {
	return strings.FieldsFunc(title, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// anyChannelTitlePattern is the regex for a title on every channel, or ""
// when the title has no letters or digits.
func anyChannelTitlePattern(title string) string {
	words := titleWords(title)
	if len(words) == 0 {
		return ""
	}
	return anyChannelPrefix + strings.Join(words, anyChannelJoin) + anyChannelSuffix
}

// anyChannelTitle turns a pattern made by anyChannelTitlePattern back into
// a readable title. It reports false for any other pattern, such as a regex
// a user wrote in mediastorm.
func anyChannelTitle(pattern string) (string, bool) {
	inner, ok := strings.CutPrefix(pattern, anyChannelPrefix)
	if !ok {
		return "", false
	}
	if inner, ok = strings.CutSuffix(inner, anyChannelSuffix); !ok || inner == "" {
		return "", false
	}
	words := strings.Split(inner, anyChannelJoin)
	for _, word := range words {
		if word == "" || len(titleWords(word)) != 1 || titleWords(word)[0] != word {
			return "", false
		}
	}
	return strings.Join(words, " "), true
}

// seriesTimerName is the name a client shows for a rule.
func seriesTimerName(rule models.RecordingRule) string {
	if rule.MatchType == models.RecordingRuleMatchRegex && rule.AllChannels {
		if title, ok := anyChannelTitle(rule.Pattern); ok {
			return title
		}
	}
	return rule.Pattern
}

// pausedRuleCovers tells whether a paused rule is the one "Record series"
// for title would create: a title rule on the programme's channel, or the
// bridge's any-channel regex for the same title.
func pausedRuleCovers(rule models.RecordingRule, anyChannel bool, ch liveChannel, title string) bool {
	if rule.Enabled {
		return false
	}
	if anyChannel {
		pattern := anyChannelTitlePattern(title)
		return rule.AllChannels && rule.MatchType == models.RecordingRuleMatchRegex && pattern != "" && strings.EqualFold(rule.Pattern, pattern)
	}
	sameChannel := strings.EqualFold(rule.ChannelID, ch.ID) || (rule.TvgID != "" && strings.EqualFold(rule.TvgID, ch.TvgID))
	return rule.MatchType == models.RecordingRuleMatchTitle && !rule.AllChannels && sameChannel && recordings.RuleMatchesTitle(rule, title)
}
