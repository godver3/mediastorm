package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"novastream/models"
)

// ReorderBackups rewrites a team's backup channel order.
func (h *SportsLinksHandler) ReorderBackups(w http.ResponseWriter, r *http.Request) {
	teamID := strings.TrimSpace(mux.Vars(r)["teamId"])
	if teamID == "" {
		http.Error(w, `{"error":"missing team id"}`, http.StatusBadRequest)
		return
	}
	var req reorderBackupsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.LinkIDs) == 0 {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	if err := h.links.ReorderBackups(r.Context(), teamID, req.LinkIDs); err != nil {
		log.Printf("[sports-links] ReorderBackups failed: %v", err)
		http.Error(w, `{"error":"failed to reorder backup channels"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetLinkedChannels is the batched lookup GameCard uses: given several team IDs (a
// scoreboard page's worth of games), return each team's current links in one round trip
// instead of one request per team.
func (h *SportsLinksHandler) GetLinkedChannels(w http.ResponseWriter, r *http.Request) {
	idsParam := strings.TrimSpace(r.URL.Query().Get("ids"))
	if idsParam == "" {
		writeSportsJSON(w, map[string]any{"linksByTeam": map[string][]models.SportsTeamChannelLink{}})
		return
	}
	teamIDs := strings.Split(idsParam, ",")
	for i := range teamIDs {
		teamIDs[i] = strings.TrimSpace(teamIDs[i])
	}
	linksByTeam, err := h.links.GetLinksForTeams(r.Context(), teamIDs)
	if err != nil {
		log.Printf("[sports-links] GetLinkedChannels failed: %v", err)
		http.Error(w, `{"error":"failed to load channel links"}`, http.StatusInternalServerError)
		return
	}
	byTvgID, byName := h.currentChannelSet(r)
	for teamID, links := range linksByTeam {
		for i := range links {
			markResolved(&links[i], byTvgID, byName)
		}
		linksByTeam[teamID] = links
	}
	writeSportsJSON(w, map[string]any{"linksByTeam": linksByTeam})
}

// Options handles CORS preflight requests.
func (h *SportsLinksHandler) Options(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// SyncTeamsFromGames adds teams appearing in the given games to sports_teams, keyed on
// league+ESPN team ID. It is a fallback for teams missing from the full team catalog:
// teams already written (by the catalog or an earlier scoreboard) are left unchanged.
func (h *SportsLinksHandler) SyncTeamsFromGames(ctx context.Context, games []models.SportsGame) {
	teams := make([]models.SportsTeamRecord, 0, len(games)*2)
	for _, game := range games {
		for _, team := range []models.SportsTeam{game.HomeTeam, game.AwayTeam} {
			if team.ID == "" {
				continue
			}
			teams = append(teams, models.SportsTeamRecord{
				ID:           fmt.Sprintf("%s:%s", game.League, team.ID),
				League:       game.League,
				EspnTeamID:   team.ID,
				Name:         team.Name,
				Location:     team.Location,
				Nickname:     team.Nickname,
				Abbreviation: team.Abbreviation,
				LogoURL:      team.LogoURL,
			})
		}
	}
	// The catalog is the reference: scoreboard data differs slightly (logos,
	// abbreviations), and writing both every tick made them overwrite each
	// other. Games only add teams the catalog has not provided.
	h.syncTeams(ctx, teams, true)
}

// SyncTeams upserts a complete league catalog (or any other batch of team identities),
// de-duplicating it before touching the datastore.
func (h *SportsLinksHandler) SyncTeams(ctx context.Context, teams []models.SportsTeamRecord) {
	h.syncTeams(ctx, teams, false)
}

// syncTeams writes new and changed teams; onlyNew skips teams already written.
func (h *SportsLinksHandler) syncTeams(ctx context.Context, teams []models.SportsTeamRecord, onlyNew bool) {
	seen := make(map[string]struct{}, len(teams))
	for _, team := range teams {
		if ctx.Err() != nil {
			return
		}
		if team.ID == "" {
			continue
		}
		if _, ok := seen[team.ID]; ok {
			continue
		}
		seen[team.ID] = struct{}{}
		team.UpdatedAt = time.Time{}
		h.syncedMu.Lock()
		last, known := h.synced[team.ID]
		h.syncedMu.Unlock()
		if known && (onlyNew || last == team) {
			continue
		}
		if err := h.links.UpsertTeam(ctx, team); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				log.Printf("[sports-links] SyncTeams: batch interrupted: %v", err)
				return
			}
			log.Printf("[sports-links] SyncTeams: upsert team %s failed: %v", team.ID, err)
			continue
		}
		h.syncedMu.Lock()
		if h.synced == nil {
			h.synced = make(map[string]models.SportsTeamRecord)
		}
		h.synced[team.ID] = team
		h.syncedMu.Unlock()
	}
}
