package notifications

import (
	"context"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"novastream/models"
	"novastream/services/calendar"
)

// HandlePlaybackUpdate converts player heartbeats into edge-triggered watch events.
func (s *Service) HandlePlaybackUpdate(userID string, update models.PlaybackProgressUpdate, percent float64) {
	if isNonNotifiablePlayback(update) {
		return
	}
	key := userID + "\x00" + update.MediaType + "\x00" + update.ItemID
	if update.PlaybackSessionID != "" {
		key = userID + "\x00" + update.PlaybackSessionID
	}
	persistedPlaybackKey := notificationPlaybackKey(update)
	now := time.Now().UTC()
	active := !update.IsPaused && !update.IsBuffering

	s.sessionMu.Lock()
	state := s.sessions[key]
	if !state.updatedAt.IsZero() && now.Sub(state.updatedAt) > 30*time.Minute {
		state = playbackSession{}
	}
	watchedKey := userID + "\x00" + persistedPlaybackKey
	if state.notificationID == "" {
		if at, ok := s.recentWatched[watchedKey]; ok && now.Sub(at) < recentWatchedWindow &&
			percent >= recentWatchedResumePercent {
			state.suppressed = true
			state.seen = true
			state.watched = true
		}
		state.profileID = userID
		state.playbackKey = persistedPlaybackKey
		state.notificationID = uuid.NewString()
	}
	state.sequence++
	notificationSession := key + "\x00" + state.notificationID
	sequence := state.sequence
	var eventTypes []string
	if active && !state.seen {
		eventTypes = append(eventTypes, models.NotificationEventWatchStarted)
		state.seen = true
	} else if active && state.paused && !state.suppressed {
		eventTypes = append(eventTypes, models.NotificationEventWatchResumed)
	}
	if percent >= 90 && !state.watched {
		eventTypes = append(eventTypes, models.NotificationEventWatchWatched)
		state.watched = true
		s.recentWatched[watchedKey] = now
	} else if active && percent < 90 && !state.watched {
		progressBucket := int(percent) / progressStepPercent
		if !state.progressSent || progressBucket != state.progressBucket {
			eventTypes = append(eventTypes, models.NotificationEventWatchProgress)
			state.progressSent = true
			state.progressBucket = progressBucket
			if state.persistedAt.IsZero() {
				state.persistedAt = now
			}
		}
	}
	touchPersistedHeartbeat := now.Sub(state.persistedAt) >= progressHeartbeatPersistInterval
	if touchPersistedHeartbeat {
		state.persistedAt = now
	}
	state.paused = update.IsPaused || update.IsBuffering
	state.updatedAt = now
	deleteUnfinishedProgress := update.PlaybackEnded && percent < 90
	if update.PlaybackEnded {
		delete(s.sessions, key)
		for _, other := range s.sessions {
			if other.profileID == userID && other.playbackKey == persistedPlaybackKey &&
				other.progressSent && !other.watched {
				deleteUnfinishedProgress = false
				break
			}
		}
	} else {
		s.sessions[key] = state
	}
	s.pruneSessionsLocked(now)
	s.sessionMu.Unlock()

	if touchPersistedHeartbeat {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := s.repo.TouchProgressMessages(ctx, userID, persistedPlaybackKey, now); err != nil {
			log.Printf("[notifications] touch progress messages profile=%s: %v", userID, err)
		}
		cancel()
	}

	for _, eventType := range eventTypes {
		eventPercent := percent
		if eventType == models.NotificationEventWatchWatched {
			eventPercent = 0
		}
		event := models.NotificationEvent{
			ID:            uuid.NewString(),
			Type:          eventType,
			ProfileID:     userID,
			ClientID:      update.ClientID,
			Title:         playbackTitle(update),
			MediaType:     update.MediaType,
			Year:          update.Year,
			SeriesTitle:   update.SeriesName,
			EpisodeTitle:  update.EpisodeName,
			SeasonNumber:  update.SeasonNumber,
			EpisodeNumber: update.EpisodeNumber,
			Position:      update.Position,
			Duration:      update.Duration,
			Percent:       eventPercent,
			PosterURL:     firstNonEmpty(update.NotificationImageURL, update.PosterURL),
			ExternalIDs:   update.ExternalIDs,
			OccurredAt:    now,
		}
		if eventType == models.NotificationEventWatchProgress || eventType == models.NotificationEventWatchWatched {
			s.notifyPlaybackLifecycle(event, notificationSession, persistedPlaybackKey, sequence)
		} else {
			s.Notify(event)
		}
	}
	if deleteUnfinishedProgress {
		s.deletePlaybackProgressNotification(userID, notificationSession, persistedPlaybackKey, sequence)
	}
}

func isNonNotifiablePlayback(update models.PlaybackProgressUpdate) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(update.SourcePath)), "recording:") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(update.MediaType)) {
	case "live", "livetv", "live-tv", "channel", "channels":
		return true
	default:
		return false
	}
}

func (s *Service) notifyPlaybackLifecycle(event models.NotificationEvent, session, recordKey string, sequence uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	channels, err := s.repo.ListChannels(ctx, event.ProfileID)
	if err != nil {
		log.Printf("[notifications] list playback channels profile=%s: %v", event.ProfileID, err)
		return
	}
	activeProgressChannels := make(map[string]bool)
	for _, channel := range channels {
		if !channel.Enabled {
			continue
		}
		action := deliveryProgressUpsert
		if event.Type == models.NotificationEventWatchWatched {
			if slices.Contains(channel.Events, models.NotificationEventWatchProgress) && channel.Type == models.NotificationChannelDiscord {
				action = deliveryProgressComplete
				activeProgressChannels[channel.ID] = true
			} else if slices.Contains(channel.Events, models.NotificationEventWatchWatched) {
				s.enqueueDelivery(delivery{channel: channel, event: event})
				continue
			} else {
				continue
			}
			s.enqueueDelivery(delivery{channel: channel, event: event, action: action, session: session, recordKey: recordKey, sequence: sequence})
			continue
		}
		if !slices.Contains(channel.Events, models.NotificationEventWatchProgress) ||
			channel.Type != models.NotificationChannelDiscord {
			continue
		}
		activeProgressChannels[channel.ID] = true
		s.enqueueDelivery(delivery{channel: channel, event: event, action: action, session: session, recordKey: recordKey, sequence: sequence})
	}
	s.enqueueInactiveProgressDeletes(ctx, event.ProfileID, session, recordKey, sequence, activeProgressChannels)
}

func (s *Service) deletePlaybackProgressNotification(profileID, session, recordKey string, sequence uint64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	channels, err := s.repo.ListChannels(ctx, profileID)
	if err != nil {
		log.Printf("[notifications] list playback channels profile=%s: %v", profileID, err)
		return
	}
	enqueued := make(map[string]bool)
	for _, channel := range channels {
		if channel.Enabled && channel.Type == models.NotificationChannelDiscord &&
			slices.Contains(channel.Events, models.NotificationEventWatchProgress) {
			s.enqueueDelivery(delivery{channel: channel, action: deliveryProgressDelete, session: session, recordKey: recordKey, sequence: sequence})
			enqueued[channel.ID] = true
		}
	}
	s.enqueueInactiveProgressDeletes(ctx, profileID, session, recordKey, sequence, enqueued)
}

func (s *Service) enqueueInactiveProgressDeletes(
	ctx context.Context,
	profileID, session, recordKey string,
	sequence uint64,
	excludedChannels map[string]bool,
) {
	messages, err := s.repo.ListProgressMessagesByPlayback(ctx, profileID, recordKey)
	if err != nil {
		log.Printf("[notifications] list durable progress messages profile=%s: %v", profileID, err)
		return
	}
	for _, message := range messages {
		if excludedChannels[message.ChannelID] {
			continue
		}
		channel, err := s.repo.GetChannel(ctx, message.ChannelID)
		if err != nil {
			log.Printf("[notifications] load durable progress channel=%s: %v", message.ChannelID, err)
			continue
		}
		if channel == nil {
			if err := s.repo.DeleteProgressMessage(ctx, message.ChannelID, recordKey); err != nil {
				log.Printf("[notifications] delete orphaned progress record channel=%s: %v", message.ChannelID, err)
			}
			continue
		}
		if channel.Type != models.NotificationChannelDiscord {
			if err := s.repo.DeleteProgressMessage(ctx, message.ChannelID, recordKey); err != nil {
				log.Printf("[notifications] delete non-Discord progress record channel=%s: %v", message.ChannelID, err)
			}
			continue
		}
		s.enqueueDelivery(delivery{
			channel:   *channel,
			action:    deliveryProgressDelete,
			session:   session,
			recordKey: recordKey,
			sequence:  sequence,
		})
	}
}

func (s *Service) enqueueDelivery(item delivery) {
	select {
	case s.deliveries <- item:
	default:
		log.Printf("[notifications] delivery queue full; dropping action=%s event=%s profile=%s",
			item.action, item.event.Type, item.event.ProfileID)
	}
}

func (s *Service) pruneSessionsLocked(now time.Time) {
	if len(s.sessions) >= 256 {
		for key, state := range s.sessions {
			if now.Sub(state.updatedAt) > 30*time.Minute {
				delete(s.sessions, key)
			}
		}
	}
	for key, at := range s.recentWatched {
		if now.Sub(at) > recentWatchedWindow {
			delete(s.recentWatched, key)
		}
	}
}

// ObserveCalendar establishes a baseline, then emits release events when an
// already-observed upcoming item becomes available.
func (s *Service) ObserveCalendar(profileID string, items []models.CalendarItem) {
	s.observeMu.Lock()
	defer s.observeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	today := time.Now().UTC().Format("2006-01-02")
	observations, err := s.repo.ListObservations(ctx, profileID)
	if err != nil {
		log.Printf("[notifications] list release observations profile=%s: %v", profileID, err)
		return
	}
	observationsByKey := make(map[string]models.NotificationObservation, len(observations))
	for _, observation := range observations {
		observationsByKey[observation.ItemKey] = observation
	}
	requirements := s.ReleaseRequirements(profileID)
	trendingBaseline, hasTrendingBaseline := observationsByKey[trendingReleaseBaselineKey]
	trendingBaselineEstablished := hasTrendingBaseline && trendingBaseline.Status == "established"
	for _, item := range items {
		if item.Source != "watchlist" && item.Source != "top-trending" && item.Source != "trending" {
			continue
		}
		key := releaseObservationKey(item)
		previous, hadPrevious := observationsByKey[key]
		event := models.NotificationEvent{
			ID:            uuid.NewString(),
			Type:          models.NotificationEventRelease,
			ProfileID:     profileID,
			Title:         item.Title,
			MediaType:     item.MediaType,
			Year:          item.Year,
			EpisodeTitle:  item.EpisodeTitle,
			SeasonNumber:  item.SeasonNumber,
			EpisodeNumber: item.EpisodeNumber,
			ReleaseType:   item.ReleaseType,
			ReleaseDate:   item.AirDate,
			Source:        item.Source,
			SourceRank:    item.SourceRank,
			PosterURL:     notificationReleaseArtwork(item),
			ExternalIDs:   item.ExternalIDs,
			OccurredAt:    time.Now().UTC(),
		}
		status := "upcoming"
		if item.ReleaseStatus == "released" {
			status = "released"
		} else if item.ReleaseStatus == "" && item.AirDate != "" && item.AirDate <= today {
			status = "released"
		}
		observation := &models.NotificationObservation{
			ProfileID: profileID,
			ItemKey:   key,
			Status:    status,
			Event:     event,
			UpdatedAt: time.Now().UTC(),
		}
		if err := s.repo.UpsertObservation(ctx, observation); err != nil {
			log.Printf("[notifications] save release observation profile=%s: %v", profileID, err)
			continue
		}
		observationsByKey[key] = *observation
		becameReleased := hadPrevious && previous.Status != status && status == "released"
		enteredTrendingReleased := !hadPrevious && status == "released" && trendingBaselineEstablished &&
			(item.Source == "top-trending" || item.Source == "trending")
		if becameReleased || enteredTrendingReleased {
			s.Notify(event)
		}
	}
	if requirements.TrendingLimit > 0 && !trendingBaselineEstablished {
		baseline := models.NotificationObservation{
			ProfileID: profileID,
			ItemKey:   trendingReleaseBaselineKey,
			Status:    "established",
			UpdatedAt: time.Now().UTC(),
		}
		if err := s.repo.UpsertObservation(ctx, &baseline); err != nil {
			log.Printf("[notifications] save trending release baseline profile=%s: %v", profileID, err)
		} else {
			observationsByKey[trendingReleaseBaselineKey] = baseline
		}
	}

	// Calendar builders intentionally drop releases after they become
	// available. Durable observations let us detect that transition even when
	// the released item is no longer present in the newly built calendar.
	for key, current := range observationsByKey {
		observation := current
		if observation.Status != "upcoming" || observation.Event.ReleaseDate == "" ||
			observation.Event.ReleaseDate > today {
			continue
		}
		observation.Status = "released"
		observation.UpdatedAt = time.Now().UTC()
		observation.Event.OccurredAt = observation.UpdatedAt
		if err := s.repo.UpsertObservation(ctx, &observation); err != nil {
			log.Printf("[notifications] release transition profile=%s: %v", profileID, err)
			continue
		}
		observationsByKey[key] = observation
		s.Notify(observation.Event)
	}
}

func (s *Service) Notify(event models.NotificationEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	channels, err := s.repo.ListChannels(ctx, event.ProfileID)
	cancel()
	if err != nil {
		log.Printf("[notifications] list channels profile=%s: %v", event.ProfileID, err)
		return
	}
	for _, channel := range channels {
		if !channel.Enabled || !slices.Contains(channel.Events, event.Type) || !channelAcceptsRelease(channel, event) {
			continue
		}
		if !s.claimDelivery(channel.ID, event) {
			continue
		}
		s.enqueueDelivery(delivery{channel: channel, event: event})
	}
}

func (s *Service) claimDelivery(channelID string, event models.NotificationEvent) bool {
	if event.Type != models.NotificationEventRelease {
		return true
	}
	identities := releaseEventIdentities(event)
	now := time.Now().UTC()
	s.deliveredMu.Lock()
	defer s.deliveredMu.Unlock()
	var matchedAt time.Time
	duplicate := false
	for _, identity := range identities {
		key := channelID + "\x00" + identity
		if deliveredAt, ok := s.delivered[key]; ok && now.Sub(deliveredAt) < 24*time.Hour {
			matchedAt = deliveredAt
			duplicate = true
			break
		}
	}
	if matchedAt.IsZero() {
		matchedAt = now
	}
	for _, identity := range identities {
		s.delivered[channelID+"\x00"+identity] = matchedAt
	}
	if duplicate {
		return false
	}
	if len(s.delivered) > 1024 {
		for existingKey, deliveredAt := range s.delivered {
			if now.Sub(deliveredAt) >= 24*time.Hour {
				delete(s.delivered, existingKey)
			}
		}
	}
	return true
}

// ReleaseRequirements tells the calendar worker which notification-only
// sources must be observed independently of the profile's calendar UI choices.
func (s *Service) ReleaseRequirements(profileID string) calendar.ReleaseRequirements {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	channels, err := s.repo.ListChannels(ctx, profileID)
	if err != nil {
		log.Printf("[notifications] load release requirements profile=%s: %v", profileID, err)
		return calendar.ReleaseRequirements{}
	}
	var requirements calendar.ReleaseRequirements
	for _, channel := range channels {
		if !channel.Enabled || !slices.Contains(channel.Events, models.NotificationEventRelease) {
			continue
		}
		if channel.NotifyWatchlist {
			requirements.Watchlist = true
		}
		if channel.NotifyTrending && channel.TrendingLimit > requirements.TrendingLimit {
			requirements.TrendingLimit = channel.TrendingLimit
		}
	}
	return requirements
}
