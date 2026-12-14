package sports

import (
	"math"
	"novastream/models"
	"strings"
)

func footballScoringTeam(play teamDetailPlay, earlier []teamDetailPlay, game models.SportsGame) string {
	if !play.Scoring || play.AwayScore == nil || play.HomeScore == nil {
		return ""
	}
	for i := len(earlier) - 1; i >= 0; i-- {
		previous := earlier[i]
		if previous.ID == play.ID || previous.AwayScore == nil || previous.HomeScore == nil {
			continue
		}
		away := *play.AwayScore - *previous.AwayScore
		home := *play.HomeScore - *previous.HomeScore
		if away > 0 && away <= 8 && home == 0 {
			return game.AwayTeam.ID
		}
		if home > 0 && home <= 8 && away == 0 {
			return game.HomeTeam.ID
		}
		return ""
	}
	return ""
}

func normalizeHockeyShots(plays []teamDetailPlay, awayID, homeID string) []models.SportsHockeyShot {
	out := []models.SportsHockeyShot{}
	seen := map[string]bool{}
	for _, p := range plays {
		kind := strings.ToLower(p.Type.Text)
		if kind != "shot" && kind != "goal" && kind != "missed" && kind != "blocked" {
			continue
		}
		if p.ID == "" || seen[p.ID] || p.Coordinate == nil || p.Coordinate.X == nil || p.Coordinate.Y == nil {
			continue
		}
		x, y := *p.Coordinate.X, *p.Coordinate.Y
		if math.IsNaN(x) || math.IsNaN(y) || math.Abs(x) > 100 || math.Abs(y) > 42.5 {
			continue
		}
		teamID := p.Team.ID
		if teamID != awayID && teamID != homeID {
			continue
		}
		// ESPN credits a blocked event to the defending team; the attempt belongs to its opponent.
		if kind == "blocked" {
			if teamID == awayID {
				teamID = homeID
			} else {
				teamID = awayID
			}
		}
		seen[p.ID] = true
		out = append(out, models.SportsHockeyShot{ID: p.ID, TeamID: teamID, X: x, Y: y, Kind: kind, Period: p.Period.DisplayValue, Clock: p.Clock.DisplayValue, Description: p.Text})
	}
	return out
}
