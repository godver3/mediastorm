package notifications

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"novastream/internal/datastore"
	"novastream/models"
)

const (
	defaultTitleTemplate = "{{eventLabel}}: {{title}}"
	defaultBodyTemplate  = "{{mediaLabel}}{{progressLabel}}{{releaseLabel}}"
)

var defaultReleaseTypes = []string{"digital", "physical"}

var validEvents = map[string]bool{
	models.NotificationEventWatchStarted:   true,
	models.NotificationEventWatchProgress:  true,
	models.NotificationEventWatchResumed:   true,
	models.NotificationEventWatchWatched:   true,
	models.NotificationEventRelease:        true,
	models.NotificationEventSystemStartup:  true,
	models.NotificationEventSystemShutdown: true,
}

var validReleaseTypes = map[string]string{
	"digital":           "digital",
	"physical":          "physical",
	"theatrical":        "theatrical",
	"theatricallimited": "theatricalLimited",
	"premiere":          "premiere",
	"tv":                "tv",
}

const trendingReleaseBaselineKey = "__baseline__:trending-releases"

type delivery struct {
	channel   models.NotificationChannel
	event     models.NotificationEvent
	action    string
	session   string
	recordKey string
	sequence  uint64
}

type playbackSession struct {
	seen           bool
	paused         bool
	watched        bool
	suppressed     bool
	progressSent   bool
	progressBucket int
	profileID      string
	playbackKey    string
	notificationID string
	sequence       uint64
	persistedAt    time.Time
	updatedAt      time.Time
}

const (
	deliveryProgressUpsert           = "progress.upsert"
	deliveryProgressComplete         = "progress.complete"
	deliveryProgressDelete           = "progress.delete"
	progressStepPercent              = 1
	progressHeartbeatTimeout         = 2 * time.Minute
	progressHeartbeatPersistInterval = 30 * time.Second
	progressReapInterval             = 15 * time.Second
	// A session that resumes an item already marked watched (stream migration,
	// player reopen) must not announce it again. Rewatches start from the top,
	// so only sessions that begin past this point are treated as continuations.
	recentWatchedWindow        = 6 * time.Hour
	recentWatchedResumePercent = 50
)

type profileProvider interface {
	Get(string) (models.User, bool)
}

type clientProvider interface {
	Get(string) (*models.Client, error)
}

type Option func(*Service)

func WithProfiles(profiles profileProvider) Option {
	return func(s *Service) { s.profiles = profiles }
}

func WithClients(clients clientProvider) Option {
	return func(s *Service) { s.clients = clients }
}

// WithMasterCheck supplies the lookup used to decide whether a profile belongs
// to a master (admin) account. Generic webhook channels are only delivered for
// such profiles.
func WithMasterCheck(fn func(profileID string) bool) Option {
	return func(s *Service) { s.profileIsMaster = fn }
}

// ErrGenericWebhookAdminOnly is returned when a non-admin account tries to use
// a generic webhook channel.
var ErrGenericWebhookAdminOnly = errors.New("generic webhooks can only be managed by an administrator; use a Discord destination instead")

// Service owns profile notification configuration, formatting, and delivery.
type Service struct {
	profiles profileProvider
	clients  clientProvider
	// profileIsMaster reports whether a profile's owning account is a master
	// account. Nil means every profile is allowed generic webhooks.
	profileIsMaster func(profileID string) bool
	repo            datastore.NotificationRepository
	httpClient      *http.Client
	postTimeout     time.Duration
	deliveries      chan delivery
	stop            chan struct{}

	sessionMu sync.Mutex
	sessions  map[string]playbackSession
	// recentWatched maps profile+playback key to when Watched last fired.
	recentWatched map[string]time.Time
	observeMu     sync.Mutex
	deliveredMu   sync.Mutex
	delivered     map[string]time.Time

	progressMessages  map[string]string
	progressSequences map[string]uint64
	progressUpdated   map[string]time.Time
}

func New(repo datastore.NotificationRepository, options ...Option) *Service {
	s := &Service{
		repo: repo,
		httpClient: &http.Client{
			CheckRedirect: sameHostRedirect,
		},
		postTimeout:       defaultPostTimeout,
		deliveries:        make(chan delivery, 256),
		stop:              make(chan struct{}),
		sessions:          make(map[string]playbackSession),
		recentWatched:     make(map[string]time.Time),
		delivered:         make(map[string]time.Time),
		progressMessages:  make(map[string]string),
		progressSequences: make(map[string]uint64),
		progressUpdated:   make(map[string]time.Time),
	}
	for _, option := range options {
		option(s)
	}
	go s.run()
	return s
}

func (s *Service) Close() {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
}

func (s *Service) ListChannels(ctx context.Context, profileID string) ([]models.NotificationChannel, error) {
	channels, err := s.repo.ListChannels(ctx, strings.TrimSpace(profileID))
	if err != nil {
		return nil, err
	}
	for i := range channels {
		channels[i].URLConfigured = channels[i].URL != ""
		channels[i].URL = ""
	}
	return channels, nil
}

func (s *Service) SaveChannel(ctx context.Context, channel models.NotificationChannel) (models.NotificationChannel, error) {
	channel.ID = strings.TrimSpace(channel.ID)
	channel.ProfileID = strings.TrimSpace(channel.ProfileID)
	channel.Name = strings.TrimSpace(channel.Name)
	channel.Type = strings.ToLower(strings.TrimSpace(channel.Type))
	channel.URL = strings.TrimSpace(channel.URL)
	channel.TitleTemplate = strings.TrimSpace(channel.TitleTemplate)
	channel.BodyTemplate = strings.TrimSpace(channel.BodyTemplate)

	if channel.ProfileID == "" {
		return models.NotificationChannel{}, errors.New("profile ID is required")
	}
	if channel.Name == "" {
		return models.NotificationChannel{}, errors.New("name is required")
	}
	if channel.Type != models.NotificationChannelDiscord && channel.Type != models.NotificationChannelWebhook {
		return models.NotificationChannel{}, errors.New("type must be discord or webhook")
	}
	channel.Events = normalizeEvents(channel.Events)
	if len(channel.Events) == 0 {
		return models.NotificationChannel{}, errors.New("select at least one event")
	}
	if slices.Contains(channel.Events, models.NotificationEventWatchProgress) &&
		channel.Type != models.NotificationChannelDiscord {
		return models.NotificationChannel{}, errors.New("progress notifications require a Discord destination")
	}
	hasReleaseEvents := slices.Contains(channel.Events, models.NotificationEventRelease)
	if hasReleaseEvents && len(channel.Events) > 1 {
		return models.NotificationChannel{}, errors.New("watch status and release status events must use separate destinations")
	}
	hasSystemEvents := slices.Contains(channel.Events, models.NotificationEventSystemStartup) ||
		slices.Contains(channel.Events, models.NotificationEventSystemShutdown)
	if hasSystemEvents && len(channel.Events) > countSystemEvents(channel.Events) {
		return models.NotificationChannel{}, errors.New("system operations and media events must use separate destinations")
	}
	if hasReleaseEvents {
		if !channel.NotifyWatchlist && !channel.NotifyTrending {
			return models.NotificationChannel{}, errors.New("select at least one release source")
		}
		if channel.ReleaseTypes == nil {
			channel.ReleaseTypes = append([]string(nil), defaultReleaseTypes...)
		} else {
			channel.ReleaseTypes = normalizeReleaseTypes(channel.ReleaseTypes)
			if len(channel.ReleaseTypes) == 0 {
				return models.NotificationChannel{}, errors.New("select at least one release type")
			}
		}
	} else {
		channel.NotifyWatchlist = false
		channel.NotifyTrending = false
		channel.ReleaseTypes = []string{}
	}
	if channel.TrendingLimit < 1 {
		channel.TrendingLimit = 20
	}
	if channel.TrendingLimit > 100 {
		channel.TrendingLimit = 100
	}
	if channel.TitleTemplate == "" {
		channel.TitleTemplate = defaultTitleTemplate
	}
	if channel.BodyTemplate == "" {
		channel.BodyTemplate = defaultBodyTemplate
	}

	now := time.Now().UTC()
	if channel.ID == "" {
		if err := validateDestination(channel.Type, channel.URL); err != nil {
			return models.NotificationChannel{}, err
		}
		channel.ID = uuid.NewString()
		channel.CreatedAt = now
		channel.UpdatedAt = now
		channel.URLConfigured = true
		if err := s.repo.CreateChannel(ctx, &channel); err != nil {
			return models.NotificationChannel{}, fmt.Errorf("create notification channel: %w", err)
		}
	} else {
		existing, err := s.repo.GetChannel(ctx, channel.ID)
		if err != nil {
			return models.NotificationChannel{}, fmt.Errorf("load notification channel: %w", err)
		}
		if existing == nil || existing.ProfileID != channel.ProfileID {
			return models.NotificationChannel{}, errors.New("notification channel not found")
		}
		if channel.URL == "" {
			channel.URL = existing.URL
		}
		if err := validateDestination(channel.Type, channel.URL); err != nil {
			return models.NotificationChannel{}, err
		}
		channel.CreatedAt = existing.CreatedAt
		channel.UpdatedAt = now
		channel.URLConfigured = channel.URL != ""
		if err := s.repo.UpdateChannel(ctx, &channel); err != nil {
			return models.NotificationChannel{}, fmt.Errorf("update notification channel: %w", err)
		}
	}

	channel.URL = ""
	return channel, nil
}

func (s *Service) DeleteChannel(ctx context.Context, profileID, id string) error {
	return s.repo.DeleteChannel(ctx, strings.TrimSpace(profileID), strings.TrimSpace(id))
}

func (s *Service) TestChannel(ctx context.Context, profileID, id string) error {
	channel, err := s.repo.GetChannel(ctx, strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if channel == nil || channel.ProfileID != strings.TrimSpace(profileID) {
		return errors.New("notification channel not found")
	}
	event := models.NotificationEvent{
		ID:         uuid.NewString(),
		Type:       models.NotificationEventWatchStarted,
		ProfileID:  channel.ProfileID,
		Title:      "Notification test",
		MediaType:  "movie",
		Percent:    42,
		OccurredAt: time.Now().UTC(),
	}
	if slices.Contains(channel.Events, models.NotificationEventWatchProgress) {
		event.Type = models.NotificationEventWatchProgress
	} else if slices.Contains(channel.Events, models.NotificationEventRelease) {
		event.Type = models.NotificationEventRelease
		event.ReleaseType = "digital"
		event.ReleaseDate = event.OccurredAt.Format("2006-01-02")
		event.Source = "test"
	} else if slices.Contains(channel.Events, models.NotificationEventSystemStartup) {
		event.Type = models.NotificationEventSystemStartup
		event.Title = "mediastorm"
		event.MediaType = "system"
		event.Percent = 0
	} else if slices.Contains(channel.Events, models.NotificationEventSystemShutdown) {
		event.Type = models.NotificationEventSystemShutdown
		event.Title = "mediastorm"
		event.MediaType = "system"
		event.Percent = 0
	}
	return s.deliver(ctx, *channel, event)
}

// NotifySystem synchronously sends a lifecycle event to every subscribed
// destination. Lifecycle delivery intentionally bypasses the background queue:
// during shutdown the process must wait for outbound requests before Docker's
// stop grace period expires and networking is removed.
func (s *Service) NotifySystem(ctx context.Context, eventType string) error {
	if eventType != models.NotificationEventSystemStartup &&
		eventType != models.NotificationEventSystemShutdown {
		return fmt.Errorf("unsupported system notification event %q", eventType)
	}
	channels, err := s.repo.ListAllChannels(ctx)
	if err != nil {
		return fmt.Errorf("list system notification channels: %w", err)
	}

	var wg sync.WaitGroup
	var errorsMu sync.Mutex
	var deliveryErrors []error
	for _, channel := range channels {
		if !channel.Enabled || !slices.Contains(channel.Events, eventType) {
			continue
		}
		channel := channel
		wg.Add(1)
		go func() {
			defer wg.Done()
			event := models.NotificationEvent{
				ID:         uuid.NewString(),
				Type:       eventType,
				ProfileID:  channel.ProfileID,
				Title:      "mediastorm",
				MediaType:  "system",
				OccurredAt: time.Now().UTC(),
			}
			if err := s.deliver(ctx, channel, event); err != nil {
				errorsMu.Lock()
				deliveryErrors = append(deliveryErrors,
					fmt.Errorf("channel %s: %w", channel.ID, err))
				errorsMu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(deliveryErrors...)
}
