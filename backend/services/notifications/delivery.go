package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"novastream/models"
)

func (s *Service) run() {
	s.reapDurableProgressMessages(time.Now().UTC())
	reaper := time.NewTicker(progressReapInterval)
	defer reaper.Stop()
	for {
		select {
		case item := <-s.deliveries:
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			var err error
			for attempt := 0; attempt < 3; attempt++ {
				err = s.deliverQueued(ctx, item)
				if err == nil {
					break
				}
				if attempt < 2 {
					select {
					case <-time.After(time.Duration(attempt+1) * 250 * time.Millisecond):
					case <-s.stop:
						cancel()
						return
					}
				}
			}
			if err != nil {
				log.Printf("[notifications] delivery failed channel=%s type=%s event=%s: %v",
					item.channel.ID, item.channel.Type, item.event.Type, err)
			}
			cancel()
		case now := <-reaper.C:
			s.reapStalePlaybackSessions(now.UTC())
			s.reapDurableProgressMessages(now.UTC())
		case <-s.stop:
			return
		}
	}
}

func (s *Service) reapStalePlaybackSessions(now time.Time) {
	type staleSession struct {
		profileID string
		session   string
		recordKey string
		sequence  uint64
	}
	staleByPlayback := make(map[string]staleSession)

	s.sessionMu.Lock()
	for key, state := range s.sessions {
		if state.updatedAt.IsZero() || now.Sub(state.updatedAt) < progressHeartbeatTimeout {
			continue
		}
		delete(s.sessions, key)
		if state.watched || !state.progressSent {
			continue
		}
		staleByPlayback[state.profileID+"\x00"+state.playbackKey] = staleSession{
			profileID: state.profileID,
			session:   key + "\x00" + state.notificationID,
			recordKey: state.playbackKey,
			sequence:  state.sequence + 1,
		}
	}
	for _, state := range s.sessions {
		if state.progressSent && !state.watched {
			delete(staleByPlayback, state.profileID+"\x00"+state.playbackKey)
		}
	}
	s.sessionMu.Unlock()

	for _, session := range staleByPlayback {
		s.deletePlaybackProgressNotification(session.profileID, session.session, session.recordKey, session.sequence)
	}
}

func (s *Service) reapDurableProgressMessages(now time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	messages, err := s.repo.ListProgressMessages(ctx)
	if err != nil {
		log.Printf("[notifications] list durable progress messages: %v", err)
		return
	}
	for _, message := range messages {
		if now.Sub(message.UpdatedAt) < progressHeartbeatTimeout {
			continue
		}
		channel, err := s.repo.GetChannel(ctx, message.ChannelID)
		if err != nil {
			log.Printf("[notifications] load durable progress channel=%s: %v", message.ChannelID, err)
			continue
		}
		if channel == nil {
			if err := s.repo.DeleteProgressMessage(ctx, message.ChannelID, message.PlaybackKey); err != nil {
				log.Printf("[notifications] delete orphaned progress record channel=%s: %v", message.ChannelID, err)
			}
			continue
		}
		s.enqueueDelivery(delivery{
			channel:   *channel,
			action:    deliveryProgressDelete,
			session:   "startup:" + uuid.NewString(),
			recordKey: message.PlaybackKey,
			sequence:  1,
		})
	}
}

func (s *Service) deliverQueued(ctx context.Context, item delivery) error {
	if item.action != "" {
		key := item.channel.ID + "\x00" + item.session
		if item.sequence <= s.progressSequences[key] {
			return nil
		}
	}
	var err error
	switch item.action {
	case deliveryProgressUpsert:
		err = s.upsertDiscordProgress(ctx, item, false)
	case deliveryProgressComplete:
		err = s.upsertDiscordProgress(ctx, item, true)
	case deliveryProgressDelete:
		err = s.deleteDiscordProgress(ctx, item)
	default:
		return s.deliver(ctx, item.channel, item.event)
	}
	if err == nil {
		key := item.channel.ID + "\x00" + item.session
		s.progressSequences[key] = item.sequence
		s.progressUpdated[key] = time.Now().UTC()
		s.pruneProgressDeliveries()
	}
	return err
}

func (s *Service) pruneProgressDeliveries() {
	if len(s.progressUpdated) < 256 {
		return
	}
	cutoff := time.Now().UTC().Add(-time.Hour)
	for key, updatedAt := range s.progressUpdated {
		if updatedAt.Before(cutoff) {
			delete(s.progressUpdated, key)
			delete(s.progressSequences, key)
		}
	}
}

func (s *Service) deliver(ctx context.Context, channel models.NotificationChannel, event models.NotificationEvent) error {
	if channel.Type == models.NotificationChannelWebhook && s.profileIsMaster != nil && !s.profileIsMaster(channel.ProfileID) {
		log.Printf("[notifications] skipping generic webhook channel %s: only administrator accounts may use generic webhooks (profile=%s)",
			channel.ID, channel.ProfileID)
		return nil
	}
	event = s.withDeviceName(s.withProfileName(channel, event))
	title, body := Format(channel, event)
	var payload any
	if channel.Type == models.NotificationChannelDiscord {
		payload = discordPayload(channel, event)
	} else {
		payload = map[string]any{
			"event":   event.Type,
			"title":   title,
			"message": body,
			"data":    event,
		}
		if !channel.IncludePoster {
			payload.(map[string]any)["data"] = withoutPoster(event)
		}
	}
	bodyJSON, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, channel.URL, bytes.NewReader(bodyJSON))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mediastorm-notifications/1.0")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("destination returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func discordPayload(channel models.NotificationChannel, event models.NotificationEvent) map[string]any {
	title, body := Format(channel, event)
	if event.Type == models.NotificationEventWatchProgress {
		body = strings.TrimSpace(body + "\n" + progressBar(event.Percent))
	}
	embed := map[string]any{
		"title":       truncate(title, 256),
		"description": truncate(body, 4096),
		"timestamp":   event.OccurredAt.Format(time.RFC3339),
	}
	if channel.IncludePoster {
		if posterURL := publicHTTPURL(event.PosterURL); posterURL != "" {
			embed["thumbnail"] = map[string]string{"url": posterURL}
		}
	}
	return map[string]any{"embeds": []any{embed}}
}

func progressBar(percent float64) string {
	const width = 20
	if percent < 0 {
		percent = 0
	} else if percent > 100 {
		percent = 100
	}
	filled := int((percent*width + 50) / 100)
	// Keep an active zero/low-percent bar from becoming one long run of hollow
	// parallelograms, which Discord renders wider than the mixed bar.
	if filled == 0 {
		filled = 1
	}
	return strings.Repeat("▰", filled) + strings.Repeat("▱", width-filled)
}

func (s *Service) upsertDiscordProgress(ctx context.Context, item delivery, complete bool) error {
	key := progressMessageCacheKey(item.channel.ID, item.recordKey)
	messageID := s.progressMessages[key]
	if messageID == "" {
		record, err := s.repo.GetProgressMessage(ctx, item.channel.ID, item.recordKey)
		if err != nil {
			return fmt.Errorf("load durable Discord progress message: %w", err)
		}
		if record != nil {
			if time.Since(record.UpdatedAt) < progressHeartbeatTimeout {
				messageID = record.MessageID
				s.progressMessages[key] = messageID
			} else {
				if err := s.deleteDiscordWebhookMessage(ctx, item.channel.URL, record.MessageID); err != nil {
					return err
				}
				if err := s.repo.DeleteProgressMessage(ctx, item.channel.ID, item.recordKey); err != nil {
					return fmt.Errorf("delete stale Discord progress record: %w", err)
				}
			}
		}
	}
	item.event = s.withDeviceName(s.withProfileName(item.channel, item.event))
	payload := discordPayload(item.channel, item.event)
	bodyJSON, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if messageID != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
			discordWebhookMessageURL(item.channel.URL, messageID, false), bytes.NewReader(bodyJSON))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "mediastorm-notifications/1.0")
		resp, err := s.httpClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			delete(s.progressMessages, key)
			if err := s.repo.DeleteProgressMessage(ctx, item.channel.ID, item.recordKey); err != nil {
				return fmt.Errorf("delete missing Discord progress record: %w", err)
			}
			messageID = ""
		} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("destination returned HTTP %d", resp.StatusCode)
		} else if complete {
			if err := s.repo.DeleteProgressMessage(ctx, item.channel.ID, item.recordKey); err != nil {
				return fmt.Errorf("delete completed Discord progress record: %w", err)
			}
			delete(s.progressMessages, key)
			return nil
		} else {
			if err := s.persistDiscordProgressMessage(ctx, item, messageID); err != nil {
				return err
			}
			return nil
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		discordWebhookMessageURL(item.channel.URL, "", true), bytes.NewReader(bodyJSON))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "mediastorm-notifications/1.0")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("destination returned HTTP %d", resp.StatusCode)
	}
	if complete {
		return s.repo.DeleteProgressMessage(ctx, item.channel.ID, item.recordKey)
	}
	var response struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&response); err != nil {
		return fmt.Errorf("decode Discord webhook response: %w", err)
	}
	if response.ID == "" {
		return errors.New("Discord webhook response did not include a message ID")
	}
	s.progressMessages[key] = response.ID
	return s.persistDiscordProgressMessage(ctx, item, response.ID)
}

func (s *Service) deleteDiscordProgress(ctx context.Context, item delivery) error {
	key := progressMessageCacheKey(item.channel.ID, item.recordKey)
	messageID := s.progressMessages[key]
	if messageID == "" {
		record, err := s.repo.GetProgressMessage(ctx, item.channel.ID, item.recordKey)
		if err != nil {
			return fmt.Errorf("load durable Discord progress message: %w", err)
		}
		if record != nil {
			messageID = record.MessageID
		}
	}
	if messageID != "" {
		if err := s.deleteDiscordWebhookMessage(ctx, item.channel.URL, messageID); err != nil {
			return err
		}
	}
	if err := s.repo.DeleteProgressMessage(ctx, item.channel.ID, item.recordKey); err != nil {
		return fmt.Errorf("delete Discord progress record: %w", err)
	}
	delete(s.progressMessages, key)
	return nil
}

func progressMessageCacheKey(channelID, recordKey string) string {
	return channelID + "\x00" + recordKey
}

func (s *Service) persistDiscordProgressMessage(ctx context.Context, item delivery, messageID string) error {
	err := s.repo.UpsertProgressMessage(ctx, &models.NotificationProgressMessage{
		ChannelID:   item.channel.ID,
		ProfileID:   item.event.ProfileID,
		PlaybackKey: item.recordKey,
		MessageID:   messageID,
		UpdatedAt:   time.Now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("persist Discord progress message: %w", err)
	}
	return nil
}

func (s *Service) deleteDiscordWebhookMessage(ctx context.Context, webhookURL, messageID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		discordWebhookMessageURL(webhookURL, messageID, false), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "mediastorm-notifications/1.0")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if (resp.StatusCode < 200 || resp.StatusCode >= 300) && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("destination returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func discordWebhookMessageURL(rawURL, messageID string, wait bool) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	if messageID != "" {
		parsed.Path = strings.TrimSuffix(parsed.Path, "/") + "/messages/" + url.PathEscape(messageID)
	}
	query := parsed.Query()
	query.Del("wait")
	if wait {
		query.Set("wait", "true")
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func (s *Service) withProfileName(channel models.NotificationChannel, event models.NotificationEvent) models.NotificationEvent {
	if s.profiles != nil {
		if profile, ok := s.profiles.Get(channel.ProfileID); ok {
			event.ProfileName = profile.Name
		}
	}
	return event
}

func (s *Service) withDeviceName(event models.NotificationEvent) models.NotificationEvent {
	if s.clients != nil && event.ClientID != "" {
		if client, err := s.clients.Get(event.ClientID); err == nil && client != nil {
			event.DeviceName = firstNonEmpty(client.Nickname, client.Name, client.DeviceName, client.DeviceType)
		}
	}
	return event
}

// Format renders the two safe, non-executable notification template sections.
func Format(channel models.NotificationChannel, event models.NotificationEvent) (string, string) {
	values := templateValues(event)
	title := render(channel.TitleTemplate, values)
	if channel.IncludeDeviceName && channel.Type == models.NotificationChannelDiscord &&
		strings.HasPrefix(event.Type, "watch.") && values["deviceName"] != "" &&
		!strings.Contains(channel.TitleTemplate, "{{deviceName}}") {
		title = values["deviceName"] + " - " + title
	}
	if channel.IncludeProfileName && channel.Type == models.NotificationChannelDiscord &&
		strings.HasPrefix(event.Type, "watch.") && values["profileName"] != "" &&
		!strings.Contains(channel.TitleTemplate, "{{profileName}}") {
		title = values["profileName"] + " - " + title
	}
	return title, render(channel.BodyTemplate, values)
}
