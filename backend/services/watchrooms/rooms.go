package watchrooms

import (
	"context"
	"errors"
	"math"
	"strings"

	"novastream/models"
)

// BindExternalSource binds the source external guests play. episode names the
// episode the source plays; nil means the room's current episode. A source is
// immutable per episode, so a host moving to a new episode rebinds and web
// guests reload onto it.
func (s *Service) BindExternalSource(ctx context.Context, actorAccountID, creatorProfileID, roomID, resource string, params map[string]string, episode *models.WatchRoomEpisode) (*models.WatchRoomExternalSource, error) {
	creator, ok := s.profiles.Get(creatorProfileID)
	if !ok || creator.AccountID != actorAccountID {
		return nil, ErrNotFound
	}
	if !creator.AllowShareLinks {
		return nil, ErrShareLinksDisabled
	}
	resource = strings.TrimSpace(resource)
	if resource == "" {
		return nil, ErrInvalidMedia
	}
	room, err := s.Get(ctx, roomID, creatorProfileID)
	if err != nil {
		return nil, err
	}
	if room.CreatorProfileID != creatorProfileID {
		return nil, ErrNotCreator
	}
	if room.Status == models.WatchRoomStatusEnded {
		return nil, ErrRoomEnded
	}
	episode, err = normalizeEpisode(episode)
	if err != nil {
		return nil, err
	}
	if episode == nil {
		episode = room.Episode
	}
	// The source is bound whether or not a share link exists yet: it is only
	// ever handed to external guests, who must join through an active invite,
	// and binding up front lets a link created mid-playback start immediately.
	bound, err := s.repo.BindExternalSource(ctx, roomID, creatorProfileID, resource, params, episode.Key(), s.now().UTC())
	if err != nil {
		return nil, err
	}
	if !bound {
		return nil, ErrSourceConflict
	}
	return s.repo.GetExternalSource(ctx, roomID)
}

func (s *Service) ExternalSourceForGuest(ctx context.Context, roomID, guestID string) (*models.WatchRoomExternalSource, error) {
	if _, err := s.GetForExternalGuest(ctx, roomID, guestID); err != nil {
		return nil, err
	}
	source, err := s.repo.GetExternalSource(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if source == nil || strings.TrimSpace(source.Resource) == "" {
		return nil, ErrSourceUnavailable
	}
	if room, err := s.repo.Get(ctx, roomID); err != nil {
		return nil, err
	} else if room != nil && room.Episode.Key() != source.EpisodeKey {
		// The host changed episode but has not bound its source yet.
		return nil, ErrSourceUnavailable
	}
	return source, nil
}

// IsExternalPlaybackDenied reports whether err from ValidateExternalPlayback
// is an authorization decision (room ended, guest gone, source changed) rather
// than a failure to reach the room store.
func IsExternalPlaybackDenied(err error) bool {
	return errors.Is(err, ErrNotMember) || errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrRoomEnded) || errors.Is(err, ErrSourceUnavailable)
}

// ValidateExternalPlayback rechecks persisted room authority for every media
// request, including already-issued playlist URLs and new HLS session creation.
func (s *Service) ValidateExternalPlayback(ctx context.Context, roomID, guestID, resource string) error {
	room, err := s.GetForExternalGuest(ctx, roomID, guestID)
	if err != nil {
		return err
	}
	if !room.ExpiresAt.After(s.now()) || (room.Status != models.WatchRoomStatusPlaying && room.Status != models.WatchRoomStatusPaused) {
		return ErrRoomEnded
	}
	source, err := s.repo.GetExternalSource(ctx, roomID)
	if err != nil {
		return err
	}
	if source == nil || source.Resource == "" || source.Resource != resource {
		return ErrSourceUnavailable
	}
	return nil
}

func (s *Service) Invitations(ctx context.Context, profileID string) ([]models.WatchRoom, error) {
	rooms, err := s.repo.ListInvitations(ctx, profileID, s.now().UTC())
	if err != nil {
		return nil, err
	}
	for i := range rooms {
		s.decorate(&rooms[i])
	}
	return rooms, nil
}

func (s *Service) Get(ctx context.Context, roomID, profileID string) (*models.WatchRoom, error) {
	allowed, err := s.repo.IsInvited(ctx, roomID, profileID)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrNotFound
	}
	room, err := s.repo.Get(ctx, roomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, ErrNotFound
	}
	if room.Status != models.WatchRoomStatusEnded && !room.ExpiresAt.After(s.now()) {
		if err := s.repo.EndExpired(ctx, roomID, s.now().UTC()); err != nil {
			return nil, err
		}
		room, err = s.repo.Get(ctx, roomID)
		if err != nil || room == nil {
			return room, err
		}
	}
	s.decorate(room)
	return room, nil
}

func (s *Service) Join(ctx context.Context, roomID, profileID, clientID string, capabilities models.WatchRoomClientCapabilities) (*models.WatchRoom, error) {
	if !supportsWatchTogether(capabilities) {
		return nil, ErrIncompatibleClient
	}
	room, err := s.Get(ctx, roomID, profileID)
	if err != nil {
		return nil, err
	}
	if room.Status == models.WatchRoomStatusEnded {
		return nil, ErrRoomEnded
	}
	if err := s.repo.Join(ctx, roomID, profileID, strings.TrimSpace(clientID), capabilities, s.now().UTC()); err != nil {
		return nil, err
	}
	return s.Get(ctx, roomID, profileID)
}

func (s *Service) SetReady(ctx context.Context, roomID, profileID string, ready bool) (*models.WatchRoom, error) {
	if err := s.requireMember(ctx, roomID, profileID); err != nil {
		return nil, err
	}
	if err := s.repo.SetReady(ctx, roomID, profileID, ready, s.now().UTC()); err != nil {
		return nil, err
	}
	return s.Get(ctx, roomID, profileID)
}

func (s *Service) UpdateState(ctx context.Context, roomID, profileID string, update models.WatchRoomStateUpdate) (*models.WatchRoom, error) {
	if err := s.requireMember(ctx, roomID, profileID); err != nil {
		return nil, err
	}
	switch update.Status {
	case models.WatchRoomStatusPlaying, models.WatchRoomStatusPaused:
	default:
		return nil, ErrInvalidState
	}
	if math.IsNaN(update.Position) || math.IsInf(update.Position, 0) || update.Position < 0 {
		return nil, ErrInvalidState
	}
	if math.IsNaN(update.Duration) || math.IsInf(update.Duration, 0) || update.Duration < 0 {
		return nil, ErrInvalidState
	}
	episode, err := normalizeEpisode(update.Episode)
	if err != nil {
		return nil, err
	}
	var episodeChange *models.WatchRoomEpisode
	if episode != nil {
		room, err := s.repo.Get(ctx, roomID)
		if err != nil {
			return nil, err
		}
		if room == nil {
			return nil, ErrNotFound
		}
		if room.Episode.Key() != episode.Key() {
			if room.CreatorProfileID != profileID {
				return nil, ErrEpisodeHostOnly
			}
			episodeChange = episode
		}
	}
	updated, err := s.repo.UpdateState(ctx, roomID, profileID, update.Status, update.Position, update.Duration, update.ExpectedRevision, episodeChange, s.now().UTC())
	if err != nil {
		return nil, err
	}
	if !updated {
		return nil, ErrRevisionConflict
	}
	return s.Get(ctx, roomID, profileID)
}

func (s *Service) Heartbeat(ctx context.Context, roomID, profileID, clientID string, buffering bool) error {
	if err := s.requireMember(ctx, roomID, profileID); err != nil {
		return err
	}
	return s.repo.Heartbeat(ctx, roomID, profileID, strings.TrimSpace(clientID), buffering, s.now().UTC())
}

func (s *Service) Leave(ctx context.Context, roomID, profileID string) error {
	room, err := s.Get(ctx, roomID, profileID)
	if err != nil {
		return err
	}
	if room.Status == models.WatchRoomStatusEnded {
		return ErrRoomEnded
	}
	return s.repo.Leave(ctx, roomID, profileID)
}

func (s *Service) End(ctx context.Context, roomID, profileID string) error {
	room, err := s.Get(ctx, roomID, profileID)
	if err != nil {
		return err
	}
	if room.Status == models.WatchRoomStatusEnded {
		return nil
	}
	ok, err := s.repo.End(ctx, roomID, profileID, s.now().UTC())
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotCreator
	}
	return nil
}

func (s *Service) Cleanup(ctx context.Context) (ended int64, deleted int64, err error) {
	now := s.now().UTC()
	return s.repo.Sweep(ctx, now, now.Add(-disconnectGrace), now.Add(-endedAuditWindow))
}

func (s *Service) requireMember(ctx context.Context, roomID, profileID string) error {
	room, err := s.Get(ctx, roomID, profileID)
	if err != nil {
		return err
	}
	if room.Status == models.WatchRoomStatusEnded {
		return ErrRoomEnded
	}
	for _, member := range room.Members {
		if member.ProfileID == profileID && member.Joined {
			return nil
		}
	}
	return ErrNotMember
}

func (s *Service) decorate(room *models.WatchRoom) {
	now := s.now().UTC()
	if room.Status == models.WatchRoomStatusPlaying && !room.WaitingForReady {
		room.Position += now.Sub(room.AnchorUpdatedAt).Seconds()
		if room.Duration > 0 && room.Position > room.Duration {
			room.Position = room.Duration
		}
	}
	for i := range room.Members {
		room.Members[i].Present = now.Sub(room.Members[i].LastSeenAt) <= presenceTTL
	}
}
