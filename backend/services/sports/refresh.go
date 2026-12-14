package sports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"novastream/models"
)

// Refresh fetches the current scoreboard for every tracked league from ESPN.
func (s *Service) Refresh(ctx context.Context) error {
	s.mu.Lock()
	if s.refreshing {
		s.mu.Unlock()
		return nil
	}
	s.refreshing = true
	s.lastError = ""
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.refreshing = false
		s.mu.Unlock()
	}()

	s.mu.RLock()
	leagues := append([]League(nil), s.leagues...)
	s.mu.RUnlock()

	// Start with the last known data for every enabled league. A refresh can
	// exhaust its shared context while workers are still waiting for a semaphore
	// slot; those workers never reach the fetch error path that normally restores
	// cached games. Seeding the result keeps transient timeouts from erasing
	// scoreboards in memory and on disk.
	nextGames := make(map[string][]models.SportsGame, len(leagues))
	s.mu.RLock()
	for _, league := range leagues {
		nextGames[league.ID] = append([]models.SportsGame(nil), s.games[league.ID]...)
	}
	s.mu.RUnlock()
	var firstErr error
	var resultMu sync.Mutex
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, 4)
	for _, league := range leagues {
		league := league
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
			case <-ctx.Done():
				resultMu.Lock()
				if firstErr == nil {
					firstErr = ctx.Err()
				}
				resultMu.Unlock()
				return
			}
			defer func() { <-semaphore }()
			games, err := s.fetchLeagueScoreboard(ctx, league)
			if err != nil {
				log.Printf("[sports] scoreboard fetch failed for %s: %v", league.ID, err)
				s.mu.RLock()
				if errors.Is(err, errPartialScoreboard) {
					games = mergeCoverageGames(s.games[league.ID], games)
				} else {
					games = s.games[league.ID]
				}
				s.mu.RUnlock()
				resultMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				nextGames[league.ID] = games
				resultMu.Unlock()
				return
			}
			resultMu.Lock()
			nextGames[league.ID] = games
			resultMu.Unlock()
		}()
	}
	wg.Wait()

	s.mu.Lock()
	s.games = nextGames
	s.lastUpdated = time.Now()
	if firstErr != nil {
		s.lastError = firstErr.Error()
	}
	s.mu.Unlock()

	if err := s.saveToDisk(); err != nil {
		log.Printf("[sports] failed to save scoreboard cache: %v", err)
	}

	return firstErr
}

func (s *Service) fetchLeagueScoreboard(ctx context.Context, league League) ([]models.SportsGame, error) {
	return s.fetchLeagueScoreboardDate(ctx, league, "")
}

func (s *Service) fetchLeagueScoreboardDate(ctx context.Context, league League, date string) ([]models.SportsGame, error) {
	if league.Provider == "cfl" {
		return s.fetchCFLScoreboardDate(ctx, date)
	}
	if league.ID == "boxing" {
		return s.fetchBoxingDate(ctx, date)
	}
	if league.Sport == "cycling" {
		return []models.SportsGame{}, nil
	}
	// Racing has multiple sessions and drivers; never synthesize a two-team matchup.
	if league.EventKind == "race" {
		return []models.SportsGame{}, nil
	}
	endpoint := fmt.Sprintf(espnScoreboardURLFmt, league.Sport, league.Slug)
	// Oversized limits (e.g. 1000) can silently fall back to 25 events.
	query := url.Values{"limit": {"200"}}
	if date != "" {
		query.Set("dates", strings.ReplaceAll(date, "-", ""))
	}
	// ESPN group IDs are sport-specific. Football 50 is CAA–South;
	// 90 covers Division I (FBS and FCS). Basketball uses 50 for Division I.
	switch league.ID {
	case "college-football":
		query.Set("groups", "90")
	case "mens-college-basketball", "womens-college-basketball":
		query.Set("groups", "50")
	}
	endpoint += "?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("espn scoreboard %s: status %d", league.ID, resp.StatusCode)
	}

	var payload espnScoreboardResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode espn scoreboard %s: %w", league.ID, err)
	}

	games := make([]models.SportsGame, 0, len(payload.Events))
	for _, event := range payload.Events {
		games = append(games, scoreboardEventGames(event, league)...)
	}
	if len(payload.Events) >= 200 || payload.Count > len(payload.Events) || payload.PageCount > max(1, payload.PageIndex) {
		return games, errPartialScoreboard
	}
	return games, nil
}

func (s *Service) fetchLeagueTeams(ctx context.Context, league League) ([]models.SportsTeamRecord, error) {
	if league.Provider == "cfl" {
		return s.fetchCFLTeams(ctx)
	}
	endpoint := fmt.Sprintf(espnTeamsURLFmt, league.Sport, league.Slug)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("espn teams %s: status %d", league.ID, resp.StatusCode)
	}

	var payload espnTeamsResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode espn teams %s: %w", league.ID, err)
	}
	teams := espnTeamsToRecords(payload, league)
	if len(teams) == 0 {
		return nil, fmt.Errorf("espn teams %s: empty team catalog", league.ID)
	}
	return teams, nil
}

func (s *Service) saveToDisk() error {
	s.mu.RLock()
	data, err := json.Marshal(s.games)
	s.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("marshal scoreboard: %w", err)
	}

	cacheDir := filepath.Join(s.storageDir, sportsCacheDir)
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return fmt.Errorf("create cache directory: %w", err)
	}

	cachePath := filepath.Join(cacheDir, sportsCacheFile)
	tmpPath := cachePath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("rename temp file: %w", err)
	}
	return nil
}

func (s *Service) loadFromDisk() error {
	cachePath := filepath.Join(s.storageDir, sportsCacheDir, sportsCacheFile)
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return err
	}
	var games map[string][]models.SportsGame
	if err := json.Unmarshal(data, &games); err != nil {
		return fmt.Errorf("unmarshal scoreboard: %w", err)
	}
	s.mu.Lock()
	s.games = games
	s.mu.Unlock()
	return nil
}
