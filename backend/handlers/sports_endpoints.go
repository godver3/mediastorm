package handlers

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"novastream/models"
)

// matchGameToChannels scores every candidate through the same token-aware team/network
// matcher used by Manage Team Channels. Current and next EPG programs can promote a
// channel. Plausible candidates are returned for manual selection.
func matchGameToChannels(game models.SportsGame, channels []LiveChannel, epgService LiveEPGNowPlayingProvider, broadcastFilter string) []models.SportsStreamMatch {
	home := identityFromTeam(game.HomeTeam, game.League)
	away := identityFromTeam(game.AwayTeam, game.League)
	nowByID := make(map[string]models.EPGNowPlaying)
	if epgService != nil {
		ids := make([]string, 0, len(channels))
		for _, channel := range channels {
			if strings.TrimSpace(channel.TvgID) != "" {
				ids = append(ids, channel.TvgID)
			}
		}
		for _, now := range epgService.GetNowPlaying(ids) {
			nowByID[strings.ToLower(now.ChannelID)] = now
		}
	}

	matches := make([]models.SportsStreamMatch, 0)
channelLoop:
	for _, channel := range channels {
		if conflictingNamedEventSport(channel.Name+" "+channel.TvgName+" "+channel.SportsMetadata, game) {
			continue
		}
		if game.EventKind == "race-session" && conflictingWatchSeries(channel.Name+" "+channel.TvgName+" "+channel.SportsMetadata, game.League) {
			continue
		}
		channelLifecycle := sportsLifecycle(channel.Name)
		if channelLifecycle == "" {
			channelLifecycle = sportsLifecycle(channel.TvgName)
		}
		if channelLifecycle == sportsLifecycleEnded || hasNonLiveSportsLabel(channel.Name) || hasNonLiveSportsLabel(channel.TvgName) {
			continue
		}
		var evidence sportsEvidence
		if broadcastFilter != "" {
			evidence = scoreBroadcastText(channel.Name, broadcastFilter)
			if evidence.score <= 0 && channel.TvgName != "" {
				evidence = scoreBroadcastText(channel.TvgName, broadcastFilter)
			}
			if evidence.score <= 0 {
				continue
			}
		} else {
			if game.EventKind != "" && game.EventKind != "matchup" {
				evidence = scoreWatchEvent(channel.Name, game)
			} else {
				evidence = scoreMatchupText(channel.Name, home, away)
			}
			var alternate sportsEvidence
			if game.EventKind != "" && game.EventKind != "matchup" {
				alternate = scoreWatchEvent(channel.TvgName, game)
			} else {
				alternate = scoreMatchupText(channel.TvgName, home, away)
			}
			if alternate.score > evidence.score {
				evidence = alternate
			}
		}

		if now, ok := nowByID[strings.ToLower(channel.TvgID)]; ok {
			if now.Current != nil && conflictingWatchSegment(now.Current.Title, game) {
				continue channelLoop
			}
			for _, program := range []*models.EPGProgram{now.Current, now.Next} {
				if program == nil {
					continue
				}
				if hasNonLiveSportsLabel(program.Title) || hasNonLiveSportsLabel(program.Description) {
					continue
				}
				programEvidence := scoreSportsProgramMatchup(program.Title, home, away)
				if game.EventKind != "" && game.EventKind != "matchup" {
					programEvidence = scoreWatchEvent(program.Title, game)
				}
				fromDescription := false
				descriptionEvidence := scoreSportsProgramMatchup(program.Description, home, away)
				if game.EventKind != "" && game.EventKind != "matchup" {
					descriptionEvidence = scoreWatchEvent(program.Description, game)
				}
				if descriptionEvidence.score > programEvidence.score {
					programEvidence = descriptionEvidence
					fromDescription = true
				}
				if programEvidence.score <= 0 {
					continue
				}
				// Descriptions without schedule evidence are suggestions, not confirmed broadcasts.
				ceiling := 1.0
				if fromDescription {
					ceiling = 0.84
				}
				if !game.StartTime.IsZero() && !program.Start.IsZero() {
					distance := program.Start.Sub(game.StartTime)
					if distance < 0 {
						distance = -distance
					}
					if distance > 6*time.Hour {
						continue
					}
					if distance <= 2*time.Hour {
						ceiling = 1
						programEvidence.score = math.Min(ceiling, programEvidence.score+0.04)
					} else {
						ceiling = 0.84
					}
				}
				programEvidence.score = math.Min(ceiling, programEvidence.score)

				if broadcastFilter != "" {
					if programEvidence.score >= strongSportsConfidence {
						evidence.score = math.Max(evidence.score, 0.99)
						evidence.reason = broadcastFilter + " with both teams in EPG"
						evidence.terms = programEvidence.terms
						evidence.program = program.Title
						evidence.on = "epg-title"
					}
				} else if programEvidence.score > evidence.score {
					programEvidence.score = math.Min(ceiling, programEvidence.score+0.04)
					programEvidence.reason = "EPG: " + programEvidence.reason
					programEvidence.program = program.Title
					programEvidence.on = "epg-title"
					if fromDescription {
						programEvidence.on = "epg-description"
					}
					evidence = programEvidence
				}
			}
		}

		if evidence.score <= 0 {
			continue
		}
		score := roundSportsConfidence(evidence.score)
		if game.EventKind == "race-session" || game.EventKind == "cycling-stage" || game.EventKind == "tournament" {
			score = math.Min(score, 0.84)
		}
		matches = append(matches, models.SportsStreamMatch{
			ChannelID: channel.ID, ChannelName: channel.Name, ChannelURL: channel.URL,
			ChannelLogo: channel.Logo, ChannelTvgID: channel.TvgID, SourceID: channel.SourceID,
			SourceName: channel.SourceName, ProgramTitle: evidence.program,
			MatchedOn: evidence.on, Broadcast: broadcastFilter, MatchedTeam: evidence.team,
			Confidence: score, ConfidenceTier: confidenceTier(score), MatchReason: evidence.reason,
			MatchedTerms: evidence.terms, LifecycleState: channelLifecycle,
		})
	}
	sortSportsStreamMatches(matches)
	return matches
}

// A full named event (or full parent card/bout) is required. Two shared words
// can otherwise match a different opponent or an unrelated tournament.
func scoreSportsEventTitle(value, title string) sportsEvidence {
	valueTokens := tokenSet(value)
	var best sportsEvidence
	for _, part := range strings.Split(title, ":") {
		terms := []string{}
		distinctive := false
		matched := true
		for _, token := range sportsTokens(part) {
			switch token {
			case "the", "and", "vs", "v", "at", "de", "of":
				continue
			}
			if watchYear.MatchString(token) {
				continue
			}
			if _, ok := valueTokens[token]; !ok {
				matched = false
				break
			}
			terms = append(terms, token)
			switch token {
			case "golf", "boxing", "mma", "ufc", "tour", "round", "event", "championship", "championships", "world", "open", "cup", "grand", "prix", "race", "live", "men", "women":
			default:
				if len(token) >= 3 && strings.IndexFunc(token, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
					distinctive = true
				}
			}
		}
		// A promotion and its numbered card identify a broadcast without fighter names.
		tokens := sportsTokens(part)
		numberedCard := len(tokens) == 2 && tokens[0] == "ufc" && watchCardNumber.MatchString(tokens[1])
		if !matched || len(terms) == 0 || (!distinctive && !numberedCard) {
			continue
		}
		score := 0.78
		if len(terms) >= 2 {
			score = math.Min(0.98, 0.82+float64(len(terms))*0.04)
		}
		if score > best.score {
			best = sportsEvidence{score: score, reason: "Event title match", terms: terms, on: "event-title"}
		}
	}
	return best
}

// Racing uses the existing generalized event contract, separate from matchup routes.
func (h *SportsHandler) GetRaces(w http.ResponseWriter, r *http.Request) {
	board := h.service.GetRaceBoard(r.Context())
	writeSportsJSON(w, board)
}

func (h *SportsHandler) GetRaceSession(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	event, err := h.service.GetRaceSession(r.Context(), vars["league"], vars["event"], vars["session"])
	if err != nil {
		http.Error(w, `{"error":"Race session unavailable"}`, http.StatusBadGateway)
		return
	}
	writeSportsJSON(w, event)
}

func (h *SportsHandler) GetCycling(w http.ResponseWriter, r *http.Request) {
	writeSportsJSON(w, h.service.GetCycling(r.Context()))
}

func (h *SportsHandler) GetCyclingStage(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	year, e1 := strconv.Atoi(vars["year"])
	stage, e2 := strconv.Atoi(vars["stage"])
	if e1 != nil || e2 != nil {
		http.Error(w, `{"error":"invalid cycling stage"}`, http.StatusBadRequest)
		return
	}
	detail, err := h.service.GetCyclingStage(r.Context(), vars["race"], year, stage)
	if err != nil {
		http.Error(w, `{"error":"cycling stage unavailable"}`, http.StatusBadGateway)
		return
	}
	writeSportsJSON(w, detail)
}

func (h *SportsHandler) GetMotoGPStandings(w http.ResponseWriter, r *http.Request) {
	writeSportsJSON(w, h.service.GetMotoGPEnrichment(r.Context(), ""))
}

func (h *SportsHandler) GetMotoGPCircuit(w http.ResponseWriter, r *http.Request) {
	writeSportsJSON(w, h.service.GetMotoGPEnrichment(r.Context(), mux.Vars(r)["event"]))
}

func (h *SportsHandler) GetLeagueStandings(w http.ResponseWriter, r *http.Request) {
	writeSportsJSON(w, h.service.GetLeagueStandings(r.Context(), mux.Vars(r)["league"]))
}

// GetF1Archive resolves an existing session before reading any external archive.
func (h *SportsHandler) GetF1Archive(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	event, err := h.service.GetRaceSession(r.Context(), "f1", vars["event"], vars["session"])
	if err != nil {
		http.Error(w, `{"error":"Race session unavailable"}`, http.StatusBadGateway)
		return
	}
	writeSportsJSON(w, h.service.GetF1Archive(r.Context(), event))
}

// GetCricketSeries exposes discovery candidates separately from supported leagues.
func (h *SportsHandler) GetCricketSeries(w http.ResponseWriter, r *http.Request) {
	series, err := h.service.DiscoverCricketSeries(r.Context())
	if err != nil && len(series) == 0 {
		http.Error(w, `{"error":"cricket series discovery unavailable"}`, http.StatusBadGateway)
		return
	}
	writeSportsJSON(w, map[string]any{"series": series, "complete": false, "stale": err != nil, "note": "Discovery candidates require scoreboard validation before activation; provider list is capped."})
}
