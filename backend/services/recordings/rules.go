package recordings

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"novastream/models"
)

func (s *Service) Delete(id string) error {
	s.cancelComskip(id)
	// Locked: a cancelled recording's goroutine may still be finalising it.
	defer s.lockRecording(id)()
	recording, err := s.Get(id)
	if err != nil {
		return err
	}
	if recording.Status == models.RecordingStatusPending && strings.TrimSpace(recording.RuleID) != "" {
		// Keep the schedule key as a tombstone so the rule expander does not
		// recreate a single occurrence the user removed from the queue.
		return s.cancelLocked(recording)
	}
	if recording.Status == models.RecordingStatusRunning || recording.Status == models.RecordingStatusStarting {
		return ErrCannotDeleteActive
	}
	if strings.TrimSpace(recording.RuleID) != "" && recording.EndAt.After(time.Now()) {
		// A rule's airing that is still on (stopped early, then deleted)
		// would be scheduled again by the rule: keep the row as the same
		// tombstone as above, without its file.
		if err := removeRecordingFiles(recording.OutputPath); err != nil {
			return err
		}
		recording.Status = models.RecordingStatusCancelled
		recording.OutputPath = ""
		recording.OutputSizeBytes = 0
		if recording.Error == pausedRuleError {
			// A paused airing comes back when its rule resumes; a deleted
			// one stays skipped.
			recording.Error = ""
		}
		recording.UpdatedAt = time.Now().UTC()
		return s.repo.Update(context.Background(), recording)
	}
	if err := removeRecordingFiles(recording.OutputPath); err != nil {
		return err
	}
	return s.repo.Delete(context.Background(), recording.ID)
}

func (s *Service) ListRules(userID string, includeAll bool) ([]models.RecordingRule, error) {
	if s.rules == nil {
		return []models.RecordingRule{}, nil
	}
	return s.rules.ListRules(context.Background(), userID, includeAll, false)
}

func (s *Service) GetRule(id string) (*models.RecordingRule, error) {
	if s.rules == nil {
		return nil, errors.New("recording rules are unavailable")
	}
	return s.rules.GetRule(context.Background(), strings.TrimSpace(id))
}

func (s *Service) CreateRule(rule models.RecordingRule) (models.RecordingRule, error) {
	if s.rules == nil {
		return models.RecordingRule{}, errors.New("recording rules are unavailable")
	}
	rule.UserID = strings.TrimSpace(rule.UserID)
	rule.Pattern = strings.TrimSpace(rule.Pattern)
	rule.ChannelID = strings.TrimSpace(rule.ChannelID)
	rule.TvgID = strings.TrimSpace(rule.TvgID)
	rule.ChannelName = strings.TrimSpace(rule.ChannelName)
	if rule.UserID == "" {
		return models.RecordingRule{}, ErrProfileRequired
	}
	if rule.Pattern == "" || len(rule.Pattern) > 512 {
		return models.RecordingRule{}, errors.New("rule pattern must contain 1 to 512 characters")
	}
	if rule.PaddingBeforeSeconds < 0 || rule.PaddingBeforeSeconds > 3600 || rule.PaddingAfterSeconds < 0 || rule.PaddingAfterSeconds > 3600 {
		return models.RecordingRule{}, errors.New("recording buffers must be between 0 and 60 minutes")
	}
	keep, err := NormalizeKeep(rule.Keep)
	if err != nil {
		return models.RecordingRule{}, err
	}
	rule.Keep = keep
	switch rule.MatchType {
	case models.RecordingRuleMatchTitle:
		if rule.TvgID == "" || rule.ChannelID == "" {
			return models.RecordingRule{}, errors.New("title rules must be attached to a channel with EPG data")
		}
		rule.AllChannels = false
	case models.RecordingRuleMatchRegex:
		if _, err := compileRecordingRegex(rule.Pattern); err != nil {
			return models.RecordingRule{}, fmt.Errorf("invalid regular expression: %w", err)
		}
		if !rule.AllChannels && rule.TvgID == "" {
			return models.RecordingRule{}, errors.New("select a channel or choose all channels")
		}
	default:
		return models.RecordingRule{}, errors.New("match type must be title or regex")
	}
	existingRules, err := s.rules.ListRules(context.Background(), rule.UserID, false, false)
	if err != nil {
		return models.RecordingRule{}, err
	}
	for _, existing := range existingRules {
		if existing.MatchType != rule.MatchType {
			continue
		}
		samePattern := existing.Pattern == rule.Pattern
		if rule.MatchType == models.RecordingRuleMatchTitle {
			samePattern = normalizeRecordingTitle(existing.Pattern) == normalizeRecordingTitle(rule.Pattern)
		}
		sameScope := existing.AllChannels == rule.AllChannels && (rule.AllChannels ||
			(existing.ChannelID != "" && strings.EqualFold(existing.ChannelID, rule.ChannelID)) ||
			(existing.TvgID != "" && strings.EqualFold(existing.TvgID, rule.TvgID)))
		if samePattern && sameScope {
			// Re-creating a rule with the other "new episodes only" choice
			// switches the existing rule rather than failing.
			if existing.NewOnly != rule.NewOnly {
				newOnly := rule.NewOnly
				return s.UpdateRule(existing.ID, models.UpdateRecordingRuleRequest{NewOnly: &newOnly})
			}
			return models.RecordingRule{}, errors.New("an equivalent recording rule already exists")
		}
	}
	rule.ID = uuid.NewString()
	rule.Enabled = true
	rule.CreatedAt = time.Now().UTC()
	rule.UpdatedAt = rule.CreatedAt
	if err := s.rules.CreateRule(context.Background(), &rule); err != nil {
		return models.RecordingRule{}, err
	}
	s.wakeRuleExpansion()
	return rule, nil
}

func (s *Service) UpdateRule(id string, update models.UpdateRecordingRuleRequest) (models.RecordingRule, error) {
	if s.rules == nil {
		return models.RecordingRule{}, errors.New("recording rules are unavailable")
	}
	s.ruleMu.Lock()
	defer s.ruleMu.Unlock()
	rule, err := s.rules.GetRule(context.Background(), strings.TrimSpace(id))
	if err != nil {
		return models.RecordingRule{}, err
	}
	if rule == nil {
		return models.RecordingRule{}, ErrRecordingNotFound
	}
	wasEnabled := rule.Enabled
	wasNewOnly := rule.NewOnly
	keepChanged := false
	if update.Keep != nil {
		keep, err := NormalizeKeep(*update.Keep)
		if err != nil {
			return models.RecordingRule{}, err
		}
		keepChanged = keep != rule.Keep.RuleKeep()
		rule.Keep = keep
	}
	if update.Enabled != nil {
		rule.Enabled = *update.Enabled
	}
	if update.NewOnly != nil {
		rule.NewOnly = *update.NewOnly
	}
	if update.PaddingBeforeSeconds != nil {
		rule.PaddingBeforeSeconds = *update.PaddingBeforeSeconds
	}
	if update.PaddingAfterSeconds != nil {
		rule.PaddingAfterSeconds = *update.PaddingAfterSeconds
	}
	if rule.PaddingBeforeSeconds < 0 || rule.PaddingBeforeSeconds > 3600 || rule.PaddingAfterSeconds < 0 || rule.PaddingAfterSeconds > 3600 {
		return models.RecordingRule{}, errors.New("recording buffers must be between 0 and 60 minutes")
	}
	rule.UpdatedAt = time.Now().UTC()
	if err := s.rules.UpdateRule(context.Background(), rule); err != nil {
		return models.RecordingRule{}, err
	}
	// Changing the filter (or pausing) parks the pending airings as "paused";
	// the next expansion pass revives the ones the rule still matches.
	if (wasEnabled && !rule.Enabled) || (rule.Enabled && wasNewOnly != rule.NewOnly) {
		if err := s.rules.PausePendingRuleRecordings(context.Background(), rule.ID, time.Now().UTC()); err != nil {
			return models.RecordingRule{}, err
		}
	}
	if update.PaddingBeforeSeconds != nil || update.PaddingAfterSeconds != nil {
		if err := s.rules.UpdatePendingRuleRecordingBuffers(context.Background(), rule.ID, rule.PaddingBeforeSeconds, rule.PaddingAfterSeconds); err != nil {
			return models.RecordingRule{}, err
		}
	}
	if update.Keep != nil && s.retention != nil {
		// The rule's recordings take its keep (they carry a copy). Applied
		// whenever a keep is given, also an unchanged one, so saving again
		// repairs a save whose apply failed. Not under the recordings' row
		// locks: a pass deleting one of them at this moment acts as if it
		// had run just before the change.
		applied, err := s.retention.ApplyRuleKeep(context.Background(), rule.ID, rule.Keep)
		if err != nil {
			return models.RecordingRule{}, err
		}
		if keepChanged || applied > 0 {
			s.wakeRetention()
		}
	}
	s.wakeRuleExpansionAfterCurrentPass()
	return *rule, nil
}

func (s *Service) DeleteRule(id string) error {
	if s.rules == nil {
		return errors.New("recording rules are unavailable")
	}
	s.ruleMu.Lock()
	defer s.ruleMu.Unlock()
	rule, err := s.rules.GetRule(context.Background(), strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if rule == nil {
		return ErrRecordingNotFound
	}
	now := time.Now().UTC()
	if err := s.rules.CancelPendingRuleRecordings(context.Background(), rule.ID, now); err != nil {
		return err
	}
	// The recordings of a deleted rule keep what they kept then: one that
	// followed the server's default keep no longer follows its changes.
	follows := rule.Keep.RuleKeep().Mode == models.RecordingKeepDefault && s.retention != nil
	if follows {
		if _, err := s.retention.ApplyRuleKeep(context.Background(), rule.ID, rule.Keep.RuleKeep().Resolve(s.DefaultKeep())); err != nil {
			return err
		}
	}
	if err := s.rules.DeleteRule(context.Background(), rule.ID); err != nil {
		if follows {
			if _, undo := s.retention.ApplyRuleKeep(context.Background(), rule.ID, rule.Keep.RuleKeep()); undo != nil {
				log.Printf("[recordings] rule %s: restoring its recordings' default keep failed: %v", rule.ID, undo)
			}
		}
		return err
	}
	return nil
}

func (s *Service) wakeRuleExpansion() {
	select {
	case s.ruleWake <- struct{}{}:
	default:
	}
}

func (s *Service) wakeRuleExpansionAfterCurrentPass() {
	go func() {
		s.ruleMu.Lock()
		s.ruleMu.Unlock()
		s.wakeRuleExpansion()
	}()
}

func (s *Service) expandEnabledRules() {
	if s.rules == nil || s.epg == nil || s.channels == nil {
		return
	}
	if !s.ruleMu.TryLock() {
		return
	}
	defer s.ruleMu.Unlock()

	rules, err := s.rules.ListRules(context.Background(), "", true, true)
	if err != nil {
		log.Printf("[recordings] list enabled rules failed: %v", err)
		return
	}
	if len(rules) == 0 {
		return
	}
	byProfile := make(map[string][]models.RecordingRule)
	for _, rule := range rules {
		byProfile[rule.UserID] = append(byProfile[rule.UserID], rule)
	}
	for profileID, profileRules := range byProfile {
		ctx := context.Background()
		if s.ctx != nil {
			ctx = s.ctx
		}
		channels, err := s.channels.RecordingChannels(ctx, profileID)
		if err != nil {
			log.Printf("[recordings] resolve channels for recurring rules failed profile=%s: %v", profileID, err)
			continue
		}
		channelByTVG := make(map[string]Channel, len(channels))
		var epgIDs []string
		seen := make(map[string]bool)
		for _, channel := range channels {
			tvgID := strings.TrimSpace(channel.TvgID)
			if tvgID == "" {
				continue
			}
			channelByTVG[strings.ToLower(tvgID)] = channel
			if !seen[strings.ToLower(tvgID)] {
				seen[strings.ToLower(tvgID)] = true
				epgIDs = append(epgIDs, tvgID)
			}
		}
		if len(epgIDs) == 0 {
			continue
		}
		offset := time.Duration(0)
		if s.epgoffset != nil {
			offset = s.epgoffset(profileID)
		}
		now := time.Now().UTC()
		horizonEnd := now.Add(7 * 24 * time.Hour)
		schedules := s.epg.GetScheduleMultiple(epgIDs, now.Add(-offset), horizonEnd.Add(-offset))
		taken, err := s.takenAirings(ctx, profileID)
		if err != nil {
			// Without the list every airing looks free and would be scheduled twice.
			log.Printf("[recordings] skipping rule expansion for profile=%s: %v", profileID, err)
			continue
		}
		for _, rule := range profileRules {
			var compiled *regexp.Regexp
			if rule.MatchType == models.RecordingRuleMatchRegex {
				compiled, err = compileRecordingRegex(rule.Pattern)
				if err != nil {
					log.Printf("[recordings] skipping invalid stored regex rule=%s: %v", rule.ID, err)
					continue
				}
			}
			for epgID, programs := range schedules {
				channel, ok := channelByTVG[strings.ToLower(epgID)]
				if !ok || channel.SourceURL == "" || !ruleMatchesChannel(rule, channel) {
					continue
				}
				guideFlagsNew := rule.NewOnly && guideMarksNewAirings(programs)
				for _, program := range programs {
					if rule.NewOnly && !isNewAiring(program, guideFlagsNew) {
						continue
					}
					program.Start = program.Start.Add(offset)
					program.Stop = program.Stop.Add(offset)
					if !program.Stop.After(now) || !program.Start.Before(horizonEnd) || !matchesRecordingRule(rule, compiled, program.Title) {
						continue
					}
					// The airing may already be recorded: a single recording of
					// it, or another rule's airing.
					if taken.covers(channel, program.Start, rule.ID) {
						continue
					}
					scheduleKey := strings.ToLower(epgID) + ":" + program.Start.UTC().Format(time.RFC3339Nano)
					job := models.Recording{
						ID:                   uuid.NewString(),
						UserID:               profileID,
						RuleID:               rule.ID,
						ScheduleKey:          scheduleKey,
						Type:                 models.RecordingTypeEPG,
						Status:               models.RecordingStatusPending,
						ChannelID:            channel.ID,
						TvgID:                channel.TvgID,
						ChannelName:          channel.Name,
						Title:                program.Title,
						Description:          program.Description,
						Guide:                guideFromProgram(program),
						SourceURL:            channel.SourceURL,
						StartAt:              program.Start.UTC(),
						EndAt:                program.Stop.UTC(),
						PaddingBeforeSeconds: rule.PaddingBeforeSeconds,
						PaddingAfterSeconds:  rule.PaddingAfterSeconds,
						Keep:                 rule.Keep.RuleKeep(),
						KeepGroup:            rule.ID,
						CreatedAt:            now,
						UpdatedAt:            now,
					}
					if created, err := s.rules.CreateScheduledRecordingIfAbsent(ctx, &job); err != nil {
						log.Printf("[recordings] materialize rule=%s channel=%s failed: %v", rule.ID, channel.ID, err)
					} else if created {
						taken.add(job)
					}
				}
			}
		}
	}
}

// guideMarksNewAirings reports whether a channel's guide flags new airings
// explicitly. When it does, an unflagged airing is treated as a rerun.
func guideMarksNewAirings(programs []models.EPGProgram) bool {
	for _, program := range programs {
		if program.New {
			return true
		}
	}
	return false
}

// isNewAiring decides whether a "new episodes only" rule records an airing.
// Guides flag either new airings (<new/>, <premiere>, <live/>) or reruns
// (<previously-shown>), sometimes both. A guide with no flags at all gives no
// way to tell, so its airings are all recorded, as before the option existed.
func isNewAiring(program models.EPGProgram, guideFlagsNew bool) bool {
	if program.New {
		return true
	}
	if program.PreviouslyShown {
		return false
	}
	return !guideFlagsNew
}

func ruleMatchesChannel(rule models.RecordingRule, channel Channel) bool {
	if rule.AllChannels {
		return true
	}
	return (rule.ChannelID != "" && strings.EqualFold(rule.ChannelID, channel.ID)) ||
		(rule.TvgID != "" && strings.EqualFold(rule.TvgID, channel.TvgID))
}

func compileRecordingRegex(pattern string) (*regexp.Regexp, error) {
	// EPG capitalization varies by provider. An explicit (?-i) in the pattern
	// still lets the user request case-sensitive matching.
	return regexp.Compile("(?i)" + pattern)
}

func matchesRecordingRule(rule models.RecordingRule, compiled *regexp.Regexp, title string) bool {
	switch rule.MatchType {
	case models.RecordingRuleMatchTitle:
		return normalizeRecordingTitle(rule.Pattern) == normalizeRecordingTitle(title)
	case models.RecordingRuleMatchRegex:
		return compiled != nil && compiled.MatchString(title)
	default:
		return false
	}
}

// RuleMatchesTitle reports whether a rule's pattern matches a programme title
// the way scheduling matches it (normalised titles, case-insensitive regex).
// Channel and new-airing conditions are not checked.
func RuleMatchesTitle(rule models.RecordingRule, title string) bool {
	var compiled *regexp.Regexp
	if rule.MatchType == models.RecordingRuleMatchRegex {
		c, err := compileRecordingRegex(rule.Pattern)
		if err != nil {
			return false
		}
		compiled = c
	}
	return matchesRecordingRule(rule, compiled, title)
}

func normalizeRecordingTitle(value string) string {
	var normalized strings.Builder
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			normalized.WriteRune(r)
		} else if normalized.Len() > 0 && !strings.HasSuffix(normalized.String(), " ") {
			normalized.WriteByte(' ')
		}
	}
	return strings.TrimSpace(normalized.String())
}
