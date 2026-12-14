package handlers

import (
	"math"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"novastream/models"
)

const strongSportsConfidence = 0.85

var sportsNoiseTokens = map[string]struct{}{
	"4k": {}, "8k": {}, "channel": {}, "feed": {}, "fhd": {}, "hd": {},
	"live": {}, "mlb": {}, "nba": {}, "nfl": {}, "nhl": {}, "premium": {},
	"sd": {}, "sport": {}, "sports": {}, "tv": {}, "uhd": {}, "us": {}, "usa": {},
}

var sportsNegativeTokens = map[string]struct{}{
	"archive": {}, "classic": {}, "movie": {}, "movies": {}, "ondemand": {},
	"ppv": {}, "raw": {}, "replay": {}, "series": {}, "vod": {},
}

// Built-in aliases are deliberately small and league-scoped. Structured ESPN location,
// nickname and abbreviation fields cover the normal path; these entries cover provider
// spellings that those fields cannot express.
var builtInTeamAliases = map[string]map[string][]string{
	"mlb": {
		"arizona diamondbacks": {"d backs", "dbacks"},
		"boston red sox":       {"bosox", "redsox"},
		"chicago white sox":    {"whitesox"},
		"new york yankees":     {"yanks"},
		"st louis cardinals":   {"cards"},
		"toronto blue jays":    {"jays"},
	},
	"nfl": {
		"new england patriots": {"pats"},
		"philadelphia eagles":  {"philly"},
		"san francisco 49ers":  {"niners", "9ers"},
	},
	"nba": {
		"boston celtics":        {"celts"},
		"golden state warriors": {"dubs"},
		"philadelphia 76ers":    {"sixers"},
	},
	"nhl": {
		"colorado avalanche":  {"avs"},
		"detroit red wings":   {"wings"},
		"montreal canadiens":  {"habs"},
		"pittsburgh penguins": {"pens"},
		"tampa bay lightning": {"bolts"},
		"toronto maple leafs": {"leafs"},
		"washington capitals": {"caps"},
	},
}

var broadcastAliases = map[string][]string{
	"abc":                    {"abc", "abc network"},
	"cbs":                    {"cbs", "cbs network"},
	"fox":                    {"fox", "fox network"},
	"nbc":                    {"nbc", "nbc network"},
	"espn":                   {"espn", "espn hd"},
	"espn unlmtd":            {"espn unlmtd", "espn unlimited"},
	"netflix":                {"netflix"},
	"peacock":                {"peacock", "peacock sports"},
	"mlb tv":                 {"mlb tv", "mlbtv"},
	"yes":                    {"yes", "yes network"},
	"nesn":                   {"nesn", "new england sports network"},
	"masn":                   {"masn", "mid atlantic sports network"},
	"chsn":                   {"chsn", "chicago sports network"},
	"sportsnet la":           {"sportsnet la", "spectrum sportsnet la", "snla"},
	"sportsnet":              {"sportsnet"},
	"tva":                    {"tva", "tva sports"},
	"rangers sports network": {"rangers sports network"},
	"nbc sports ca":          {"nbc sports ca", "nbc sports california", "nbcsca"},
	"nbc sports phil":        {"nbc sports phil", "nbc sports philly", "nbc sports philadelphia", "nbcsp"},
	"angels tv":              {"angels tv", "angelstv"},
	"bravesvision":           {"bravesvision", "braves vision"},
	"brewers tv":             {"brewers tv", "brewerstv"},
	"cardinals tv":           {"cardinals tv", "cardinalstv"},
	"cleguardians tv":        {"cleguardians tv", "cle guardians tv", "cleveland guardians tv", "guardians tv", "guardianstv"},
	"mariners tv":            {"mariners tv", "marinerstv"},
	"padres tv":              {"padres tv", "padrestv"},
	"rays tv":                {"rays tv", "raystv"},
	"rockies tv":             {"rockies tv", "rockiestv"},
	"royals tv":              {"royals tv", "royalstv"},
	"tigers tv":              {"tigers tv", "tigerstv"},
	"twins tv":               {"twins tv", "twinstv"},
}

type sportsTeamIdentity struct {
	league       string
	name         string
	location     string
	nickname     string
	abbreviation string
	aliases      []string
}

type sportsEvidence struct {
	score     float64
	reason    string
	terms     []string
	team      string
	on        string
	program   string
	lifecycle string
}

const (
	sportsLifecycleLive  = "live"
	sportsLifecycleEnded = "ended"
)

// normalizeSportsTextCache memoizes normalizeSportsText's (expensive: Unicode NFD
// decomposition over the full string) result per distinct input. Auto-link preview scores
// every channel against every team in a league (e.g. 30 teams x tens of thousands of
// channels on a large Xtream playlist), and the same channel.Name/TvgName gets normalized
// once per team - without caching, that's the same NFD decomposition repeated dozens of
// times per channel, which is what made /sports/leagues/{id}/auto-link/preview hang
// (found by calling it directly against a ~57k-channel test playlist: 30+ seconds, no
// response). sync.Map since handler requests can run concurrently; unbounded but bounded in
// practice by the number of distinct channel/team-name strings ever seen (a few MB at most).
var normalizeSportsTextCache sync.Map

func normalizeSportsText(value string) string {
	if cached, ok := normalizeSportsTextCache.Load(value); ok {
		return cached.(string)
	}
	result := normalizeSportsTextUncached(value)
	normalizeSportsTextCache.Store(value, result)
	return result
}

func normalizeSportsTextUncached(value string) string {
	value = norm.NFD.String(strings.ToLower(value))
	var b strings.Builder
	space := false
	for _, r := range value {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func sportsTokens(value string) []string {
	return strings.Fields(normalizeSportsText(value))
}

func tokenSet(value string) map[string]struct{} {
	set := make(map[string]struct{})
	for _, token := range sportsTokens(value) {
		set[token] = struct{}{}
	}
	return set
}

func containsAllTokens(target string, wanted []string) bool {
	if len(wanted) == 0 {
		return false
	}
	set := tokenSet(target)
	for _, token := range wanted {
		if _, ok := set[token]; !ok {
			return false
		}
	}
	return true
}

func containsMatchupMarker(value string) bool {
	normed := " " + normalizeSportsText(value) + " "
	return strings.Contains(normed, " vs ") || strings.Contains(normed, " versus ") ||
		strings.Contains(normed, " at ") || strings.Contains(value, "@")
}

// sportsLifecycle recognizes provider-owned state prefixes only when they occupy their
// own leading segment. This catches "End | ..." without treating Weekend or "end zone"
// as feed state.
func sportsLifecycle(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return ""
	}
	first := trimmed
	if index := strings.IndexAny(first, "|:-"); index >= 0 {
		first = first[:index]
	}
	switch normalizeSportsText(first) {
	case "end", "ended", "finished", "off air", "offline":
		return sportsLifecycleEnded
	case "live":
		return sportsLifecycleLive
	default:
		return ""
	}
}

func sportsMatchSegments(value string) []string {
	if !strings.ContainsAny(value, "|:") {
		return []string{value}
	}
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == '|' || r == ':' })
	segments := make([]string, 0, len(parts))
	for _, part := range parts {
		if normalizeSportsText(part) == "" || sportsLifecycle(part) != "" {
			continue
		}
		segments = append(segments, part)
	}
	if len(segments) == 0 {
		return []string{value}
	}
	return segments
}

func confidenceTier(score float64) string {
	if score >= strongSportsConfidence {
		return "strong"
	}
	return "possible"
}

func roundSportsConfidence(score float64) float64 {
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return math.Round(score*100) / 100
}

func identityFromTeam(team models.SportsTeam, league string) sportsTeamIdentity {
	return makeSportsIdentity(league, team.Name, team.Location, team.Nickname, team.Abbreviation)
}

func identityFromRecord(team models.SportsTeamRecord) sportsTeamIdentity {
	return makeSportsIdentity(team.League, team.Name, team.Location, team.Nickname, team.Abbreviation)
}

func makeSportsIdentity(league, name, location, nickname, abbreviation string) sportsTeamIdentity {
	name = strings.TrimSpace(name)
	location = strings.TrimSpace(location)
	nickname = strings.TrimSpace(nickname)

	// Older rows have no structured identity. Prefer known multi-word suffixes before
	// falling back to the final token.
	if location == "" || nickname == "" {
		normName := normalizeSportsText(name)
		knownSuffixes := []string{"red sox", "white sox", "blue jays", "maple leafs", "red wings", "trail blazers"}
		for _, suffix := range knownSuffixes {
			if strings.HasSuffix(normName, suffix) {
				nickname = suffix
				location = strings.TrimSpace(strings.TrimSuffix(normName, suffix))
				break
			}
		}
		if nickname == "" {
			parts := strings.Fields(name)
			if len(parts) > 0 {
				nickname = parts[len(parts)-1]
				location = strings.Join(parts[:len(parts)-1], " ")
			}
		}
	}

	identity := sportsTeamIdentity{
		league:       strings.ToLower(strings.TrimSpace(league)),
		name:         name,
		location:     location,
		nickname:     nickname,
		abbreviation: abbreviation,
	}
	if aliases := builtInTeamAliases[identity.league][normalizeSportsText(name)]; len(aliases) > 0 {
		identity.aliases = aliases
	}
	return identity
}

func meaningfulExtraTokens(target string, matched []string) []string {
	matchedSet := make(map[string]struct{}, len(matched))
	for _, token := range matched {
		matchedSet[token] = struct{}{}
	}
	var extras []string
	for _, token := range sportsTokens(target) {
		if _, ok := matchedSet[token]; ok {
			continue
		}
		if _, ok := sportsNoiseTokens[token]; ok {
			continue
		}
		allDigits := true
		for _, r := range token {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			continue
		}
		extras = append(extras, token)
	}
	return extras
}

func hasNegativeSportsLabel(target string) bool {
	for token := range tokenSet(target) {
		if _, ok := sportsNegativeTokens[token]; ok {
			return true
		}
	}
	return false
}

func unknownSportsParticipant(name string) bool {
	switch normalizeSportsText(name) {
	case "", "tbd", "tba", "unknown", "to be determined", "to be announced":
		return true
	}
	return false
}

func scoreTextForTeam(target string, team sportsTeamIdentity, permanentLink bool) sportsEvidence {
	if unknownSportsParticipant(team.name) {
		return sportsEvidence{}
	}
	normTarget := normalizeSportsText(target)
	if normTarget == "" {
		return sportsEvidence{}
	}
	fullTokens := sportsTokens(team.name)
	locationTokens := sportsTokens(team.location)
	nicknameTokens := sportsTokens(team.nickname)
	abbrTokens := sportsTokens(team.abbreviation)

	if normTarget == normalizeSportsText(team.name) {
		return sportsEvidence{score: 1, reason: "Exact team name", terms: fullTokens, team: team.name}
	}
	if containsAllTokens(target, fullTokens) {
		extras := meaningfulExtraTokens(target, fullTokens)
		score := 0.96
		if len(extras) == 1 {
			score = 0.92
		} else if len(extras) > 1 {
			score = 0.86
		}
		if permanentLink && containsMatchupMarker(target) {
			score = 0.58
		}
		if hasNegativeSportsLabel(target) {
			score -= 0.18
		}
		return sportsEvidence{score: score, reason: "Full team name", terms: fullTokens, team: team.name}
	}

	for _, alias := range team.aliases {
		aliasTokens := sportsTokens(alias)
		if containsAllTokens(target, aliasTokens) {
			score := 0.88
			if permanentLink && containsMatchupMarker(target) {
				score = 0.52
			}
			return sportsEvidence{score: score, reason: "Team alias", terms: aliasTokens, team: team.name}
		}
	}

	if containsAllTokens(target, nicknameTokens) {
		score := 0.82
		if len(nicknameTokens) == 1 && len(nicknameTokens[0]) < 4 {
			score = 0
		}
		if permanentLink && containsMatchupMarker(target) {
			score = 0.48
		}
		if hasNegativeSportsLabel(target) {
			score -= 0.18
		}
		return sportsEvidence{score: score, reason: team.nickname + " nickname", terms: nicknameTokens, team: team.name}
	}

	if len(abbrTokens) == 1 && len(abbrTokens[0]) >= 3 && containsAllTokens(target, abbrTokens) {
		score := 0.72
		if normTarget == abbrTokens[0] {
			score = 0.8
		}
		return sportsEvidence{score: score, reason: "Team abbreviation", terms: abbrTokens, team: team.name}
	}

	if containsAllTokens(target, locationTokens) {
		// A bare city is weak evidence. If the target has another meaningful word it
		// likely names a different team from the same market (Capitals vs Nationals).
		if len(meaningfulExtraTokens(target, locationTokens)) > 0 {
			return sportsEvidence{}
		}
		return sportsEvidence{score: 0.42, reason: "Team location only", terms: locationTokens, team: team.name}
	}
	return sportsEvidence{}
}
