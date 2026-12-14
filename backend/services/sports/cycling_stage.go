package sports

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

func normalizeCyclingResults(raw []asoRanking, stage *CyclingStage, year int, number int, now time.Time) {
	records := map[string]asoRanking{}
	for _, r := range raw {
		records[r.Bind+":"+r.ID] = r
	}
	for _, kind := range []string{"ite", "itg", "ttt"} {
		if kind == "ttt" && stage.Terrain != "Team time trial" {
			continue
		}
		result := cyclingResults{State: "pending", Source: cyclingSource(now, 0), Reason: "No finish classification was found in this feed capture."}
		matches := []asoRanking{}
		for _, r := range raw {
			if r.Bind != fmt.Sprintf("rankingType-%d-%d", year, number) || r.Type != kind {
				continue
			}
			cp, ok := records[r.Checkpoint]
			if !ok {
				continue
			}
			arrival := false
			for _, t := range cp.CheckpointTypes {
				if t.Type == "arrival" && t.Code == "A" {
					arrival = true
				}
			}
			hasArrivalType := false
			for _, kind := range r.Types {
				if kind == "A" {
					hasArrivalType = true
				}
			}
			if arrival && hasArrivalType {
				matches = append(matches, r)
			}
		}
		// Never guess between conflicting checkpoint classifications.
		if len(matches) == 1 {
			r := matches[0]
			result.Source = cyclingSource(now, r.UpdatedAt)
			result.Data = []cyclingResult{}
			seen := map[string]bool{}
			partial := false
			for _, entry := range r.Rankings {
				rider, ok := records[entry.Rider]
				identity := entry.Rider
				if kind == "ttt" {
					// ASO TTT rows reference a representative rider; resolve the team
					// without presenting the representative as an individual result.
					team, teamOK := records[rider.Team]
					identity = rider.Team
					if !ok || !teamOK || team.Bind != fmt.Sprintf("team-%d", year) || team.Name == "" || seen[identity] {
						partial = true
						continue
					}
					rider.Firstname, rider.Lastname = team.Name, ""
				}
				if !ok || rider.Firstname == "" || (kind != "ttt" && rider.Lastname == "") || seen[identity] {
					partial = true
					continue
				}
				seen[identity] = true
				rank := entry.Position
				if rank < 0 {
					rank = 0
				}
				gap := ""
				if rank > 0 {
					gap = cyclingTime(entry.Relative, true)
				}
				bib, nationality := 0, ""
				if kind != "ttt" {
					if rider.Bib > 0 && rider.Bib < 10000 {
						bib = rider.Bib
					}
					code := strings.ToUpper(strings.TrimSpace(rider.Nationality))
					if len(code) == 3 && strings.Trim(code, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" {
						nationality = code
					}
				}
				result.Data = append(result.Data, cyclingResult{Bib: bib, Nationality: nationality, ID: stage.ID + ":" + identity, Name: strings.TrimSpace(rider.Firstname + " " + rider.Lastname), Team: records[rider.Team].Name, Rank: rank, Time: cyclingTime(entry.Absolute, false), Gap: gap})
			}
			if len(result.Data) > 0 {
				result.State = "available"
				result.Reason = ""
				if partial {
					result.State = "stale"
					result.Reason = "Some riders could not be resolved."
				}
				sort.SliceStable(result.Data, func(i, j int) bool {
					a, b := result.Data[i].Rank, result.Data[j].Rank
					if a == 0 {
						return false
					}
					if b == 0 {
						return true
					}
					return a < b
				})
			}
		}
		if kind == "ite" {
			stage.Results = result
		} else if kind == "ttt" {
			stage.TeamResults = &cyclingTeamResults{State: result.State, Source: result.Source, Reason: result.Reason}
			for _, row := range result.Data {
				stage.TeamResults.Data = append(stage.TeamResults.Data, cyclingTeamResult{ID: row.ID, TeamID: strings.TrimPrefix(row.ID, stage.ID+":"), Name: row.Name, Rank: row.Rank, Time: row.Time, Gap: row.Gap})
			}
			if result.State == "stale" {
				stage.TeamResults.Reason = "Some teams could not be resolved."
			}
		} else {
			stage.GeneralClassification = result
		}
	}
}

func (s *Service) GetCyclingStage(ctx context.Context, raceID string, year, number int) (CyclingStage, error) {
	if year != time.Now().UTC().Year() || number < 1 || number > 40 {
		return CyclingStage{}, fmt.Errorf("unsupported cycling date or stage")
	}
	// Resolve calendar-only entries from the trusted board before organizer lookup.
	if number == 1 {
		for _, race := range s.GetCycling(ctx).Data {
			parts := strings.Split(race.ID, ":")
			if len(parts) == 3 && parts[1] == raceID && race.CalendarOnly && len(race.Stages) > 0 {
				return race.Stages[0], nil
			}
		}
	}
	var c cyclingCompetition
	for _, candidate := range cyclingCompetitions {
		if candidate.id == raceID {
			c = candidate
		}
	}
	if c.id == "" {
		return CyclingStage{}, fmt.Errorf("unsupported cycling race")
	}
	board := s.GetCycling(ctx)
	id := fmt.Sprintf("%s:%d:%d", cyclingLeagueID(raceID), year, number)
	var stage CyclingStage
	for _, race := range board.Data {
		for _, candidate := range race.Stages {
			if candidate.ID == id {
				stage = candidate
			}
		}
	}
	if stage.ID == "" {
		return stage, fmt.Errorf("stage not found")
	}
	if raceID == "cro-race" || raceID == "road-worlds" {
		return stage, nil
	}
	cache := &s.cycling
	cache.detailMu.Lock()
	defer cache.detailMu.Unlock()
	if cache.stages == nil {
		cache.stages = map[string]cyclingStageCache{}
	}
	now := time.Now()
	old, exists := cache.stages[id]
	if exists && now.Before(old.expires) {
		return old.stage, nil
	}
	if stage.Status == "cancelled" || stage.Status == "scheduled" {
		s.enrichCyclingGuide(ctx, &stage, year, number, now)
		return stage, nil
	}
	var raw []asoRanking
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var err error
	if c.id == "giro" {
		err = s.enrichGiroStage(requestCtx, &stage, year, number, now)
	} else {
		err = s.racingJSON(requestCtx, fmt.Sprintf("https://%s/api/rankingType-%d-%d", c.host, year, number), &raw)
	}
	ttl := 5 * time.Minute
	if err != nil {
		ttl = 30 * time.Second
		if exists {
			stage = old.stage
		}
		if stage.TeamResults != nil {
			if len(stage.TeamResults.Data) > 0 {
				stage.TeamResults.State = "stale"
			} else {
				stage.TeamResults.State = "unavailable"
			}
			stage.TeamResults.Reason = "The cycling results feed could not be reached."
		}
		for _, module := range []*cyclingResults{&stage.Results, &stage.GeneralClassification} {
			if len(module.Data) > 0 {
				module.State = "stale"
			} else {
				module.State = "unavailable"
			}
			module.Reason = "The cycling results feed could not be reached."
		}
	} else if c.id != "giro" {
		normalizeCyclingResults(raw, &stage, year, number, now)
	}
	if c.id == "giro" && err == nil && stage.GeneralClassification.State == "unavailable" && exists && len(old.stage.GeneralClassification.Data) > 0 {
		reason := stage.GeneralClassification.Reason
		stage.GeneralClassification = old.stage.GeneralClassification
		stage.GeneralClassification.State = "stale"
		stage.GeneralClassification.Reason = reason
		ttl = 30 * time.Second
	}
	if c.oneDay {
		markCyclingOneDay(&stage)
	}
	s.enrichCyclingGuide(ctx, &stage, year, number, now)
	if stage.RouteGuide != nil && (stage.RouteGuide.State == "stale" || stage.RouteGuide.State == "unavailable") {
		ttl = 30 * time.Second
	}
	if len(cache.stages) >= 32 {
		oldest := ""
		var expiry time.Time
		for key, value := range cache.stages {
			if oldest == "" || value.expires.Before(expiry) {
				oldest = key
				expiry = value.expires
			}
		}
		delete(cache.stages, oldest)
	}
	cache.stages[id] = cyclingStageCache{stage: stage, expires: now.Add(ttl)}
	return stage, nil
}
