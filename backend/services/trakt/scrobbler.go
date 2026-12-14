package trakt

import (
	"errors"
	"log"
	"strconv"
	"time"

	"novastream/config"
	"novastream/models"
)

// UserService provides access to user profile data for scrobbling.
type UserService interface {
	Get(id string) (models.User, bool)
}

// Scrobbler syncs watch history to Trakt using per-profile account credentials.
type Scrobbler struct {
	client        *Client
	configManager *config.Manager
	userService   UserService
}

// NewScrobbler creates a new Trakt scrobbler.
func NewScrobbler(client *Client, configManager *config.Manager) *Scrobbler {
	return &Scrobbler{
		client:        client,
		configManager: configManager,
	}
}

// SetUserService sets the user service for looking up profile Trakt account associations.
func (s *Scrobbler) SetUserService(userService UserService) {
	s.userService = userService
}

// IsEnabled returns whether any Trakt account is connected and available for scrobbling.
func (s *Scrobbler) IsEnabled() bool {
	settings, err := s.configManager.Load()
	if err != nil {
		return false
	}
	for _, account := range settings.Trakt.Accounts {
		if account.ScrobblingEnabled && account.AccessToken != "" {
			return true
		}
	}
	return false
}

// IsEnabledForUser returns whether a specific user is linked to a connected Trakt account.
func (s *Scrobbler) IsEnabledForUser(userID string) bool {
	account := s.getAccountForUser(userID)
	return account != nil && account.ScrobblingEnabled && account.AccessToken != ""
}

// getAccountForUser returns the Trakt account associated with the given user, or nil if none.
func (s *Scrobbler) getAccountForUser(userID string) *config.TraktAccount {
	if s.userService == nil {
		return nil
	}

	user, ok := s.userService.Get(userID)
	if !ok || user.TraktAccountID == "" {
		return nil
	}

	settings, err := s.configManager.Load()
	if err != nil {
		return nil
	}

	return settings.Trakt.GetAccountByID(user.TraktAccountID)
}

// getAccessTokenForUser returns a valid access token for the user's Trakt account, refreshing if needed.
func (s *Scrobbler) getAccessTokenForUser(userID string) (string, error) {
	account := s.getAccountForUser(userID)
	if account == nil {
		return "", nil
	}

	return s.client.EnsureValidToken(account, s.configManager)
}

// ScrobbleMovie syncs a watched movie to Trakt for the given user.
func (s *Scrobbler) ScrobbleMovie(userID string, tmdbID, tvdbID int, imdbID string, watchedAt time.Time) error {
	if !s.IsEnabledForUser(userID) {
		log.Printf("[trakt] scrobbling not enabled for user %s", userID)
		return nil
	}

	accessToken, err := s.getAccessTokenForUser(userID)
	if err != nil || accessToken == "" {
		return err
	}

	// Use a client bound to this account's credentials
	client := s.client.ForAccount(s.getAccountForUser(userID))

	watchedAtStr := watchedAt.UTC().Format(time.RFC3339)
	return client.AddMovieToHistory(accessToken, tmdbID, tvdbID, imdbID, watchedAtStr)
}

// ScrobbleEpisode syncs a watched episode to Trakt using any available show ID
// (TVDB preferred, falling back to TMDB/IMDB/Trakt from externalIDs) plus
// season/episode for the given user.
func (s *Scrobbler) ScrobbleEpisode(userID string, showTVDBID, season, episode int, watchedAt time.Time, externalIDs map[string]string) error {
	if !s.IsEnabledForUser(userID) {
		log.Printf("[trakt] scrobbling not enabled for user %s", userID)
		return nil
	}

	showIDs := ShowSyncIDs(showTVDBID, externalIDs)
	if showIDs == (SyncIDs{}) {
		log.Printf("[trakt] skipping episode scrobble for user %s: no show IDs available (s%02de%02d)", userID, season, episode)
		return nil
	}

	accessToken, err := s.getAccessTokenForUser(userID)
	if err != nil || accessToken == "" {
		return err
	}

	// Use a client bound to this account's credentials
	client := s.client.ForAccount(s.getAccountForUser(userID))

	watchedAtStr := watchedAt.UTC().Format(time.RFC3339)
	episodeIDs := episodeSyncIDs(externalIDs)
	err = client.AddEpisodeToHistoryForShow(accessToken, showIDs, season, episode, watchedAtStr, episodeIDs)
	if !errors.Is(err, ErrNotFound) {
		return err
	}

	absoluteEpisode := traktAbsoluteEpisodeNumber(episode, externalIDs)
	if absoluteEpisode == episode {
		return err
	}
	log.Printf("[trakt] canonical history scrobble failed for S%02dE%02d; retrying absolute episode %d", season, episode, absoluteEpisode)
	return client.AddEpisodeToHistoryForShow(accessToken, showIDs, season, absoluteEpisode, watchedAtStr, episodeIDs)
}

func (s *Scrobbler) UnscrobbleMovie(userID string, tmdbID, tvdbID int, imdbID string) error {
	if !s.IsEnabledForUser(userID) {
		return nil
	}
	accessToken, err := s.getAccessTokenForUser(userID)
	if err != nil || accessToken == "" {
		return err
	}
	client := s.client.ForAccount(s.getAccountForUser(userID))
	_, err = client.RemoveFromHistory(accessToken, SyncHistoryRequest{Movies: []SyncMovie{{
		IDs: SyncIDs{TMDB: tmdbID, TVDB: tvdbID, IMDB: imdbID},
	}}})
	return err
}

func (s *Scrobbler) UnscrobbleEpisode(userID string, showTVDBID, season, episode int, externalIDs map[string]string) error {
	if !s.IsEnabledForUser(userID) {
		return nil
	}
	showIDs := ShowSyncIDs(showTVDBID, externalIDs)
	if showIDs == (SyncIDs{}) || season <= 0 || episode <= 0 {
		return nil
	}
	accessToken, err := s.getAccessTokenForUser(userID)
	if err != nil || accessToken == "" {
		return err
	}
	client := s.client.ForAccount(s.getAccountForUser(userID))
	resp, err := client.RemoveFromHistory(accessToken, SyncHistoryRequest{Shows: []SyncShow{{
		IDs: showIDs,
		Seasons: []SyncSeason{{Number: season, Episodes: []SyncEpisode{{
			Number: episode,
			IDs:    episodeSyncIDs(externalIDs),
		}}}},
	}}})
	if err != nil || resp == nil || len(resp.NotFound.Shows) == 0 {
		return err
	}
	absoluteEpisode := traktAbsoluteEpisodeNumber(episode, externalIDs)
	if absoluteEpisode == episode {
		return nil
	}
	log.Printf("[trakt] canonical history removal failed for S%02dE%02d; retrying absolute episode %d", season, episode, absoluteEpisode)
	_, err = client.RemoveFromHistory(accessToken, SyncHistoryRequest{Shows: []SyncShow{{
		IDs: showIDs,
		Seasons: []SyncSeason{{Number: season, Episodes: []SyncEpisode{{
			Number: absoluteEpisode,
			IDs:    episodeSyncIDs(externalIDs),
		}}}},
	}}})
	return err
}

// ShowSyncIDs builds show-level Trakt sync IDs from an explicit TVDB ID plus
// whatever show identifiers are present in an external-ID map. Episodes from
// tmdb-only metadata sources must still be addressable on Trakt.
func ShowSyncIDs(showTVDBID int, externalIDs map[string]string) SyncIDs {
	ids := SyncIDs{}
	if showTVDBID > 0 {
		ids.TVDB = showTVDBID
	}
	if externalIDs == nil {
		return ids
	}
	if ids.TVDB == 0 {
		if v, err := strconv.Atoi(externalIDs["tvdb"]); err == nil && v > 0 {
			ids.TVDB = v
		}
	}
	if v, err := strconv.Atoi(externalIDs["tmdb"]); err == nil && v > 0 {
		ids.TMDB = v
	}
	if v, err := strconv.Atoi(externalIDs["trakt"]); err == nil && v > 0 {
		ids.Trakt = v
	}
	if imdb := externalIDs["imdb"]; imdb != "" {
		ids.IMDB = imdb
	}
	return ids
}

func episodeSyncIDs(externalIDs map[string]string) SyncIDs {
	ids := SyncIDs{}
	if externalIDs == nil {
		return ids
	}
	if v, err := strconv.Atoi(externalIDs["episodeTvdb"]); err == nil && v > 0 {
		ids.TVDB = v
	}
	if v, err := strconv.Atoi(externalIDs["episodeTmdb"]); err == nil && v > 0 {
		ids.TMDB = v
	}
	if v, err := strconv.Atoi(externalIDs["episodeTrakt"]); err == nil && v > 0 {
		ids.Trakt = v
	}
	if imdb := externalIDs["episodeImdb"]; imdb != "" {
		ids.IMDB = imdb
	}
	return ids
}

func traktAbsoluteEpisodeNumber(localEpisode int, externalIDs map[string]string) int {
	if externalIDs == nil {
		return localEpisode
	}
	if absolute, err := strconv.Atoi(externalIDs["absoluteEpisode"]); err == nil && absolute > 0 {
		return absolute
	}
	return localEpisode
}
