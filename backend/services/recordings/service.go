package recordings

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"novastream/internal/datastore"
	"novastream/models"
)

var (
	ErrUserIDRequired      = errors.New("user id is required")
	ErrRecordingNotFound   = errors.New("recording not found")
	ErrRuleExists          = errors.New("an equivalent recording rule already exists")
	ErrProfileRequired     = errors.New("profile id is required")
	ErrChannelIDRequired   = errors.New("channel id is required")
	ErrChannelNameRequired = errors.New("channel name is required")
	ErrSourceURLRequired   = errors.New("source url is required")
	ErrStartRequired       = errors.New("start time is required")
	ErrEndRequired         = errors.New("end time is required")
	ErrInvalidTimeWindow   = errors.New("end time must be after start time")
	ErrPaddingOutOfRange   = errors.New("padding must be between 0 and 3600 seconds")
	ErrRecordingTooLong    = errors.New("recording window must not exceed 24 hours")
	ErrCannotDeleteActive  = errors.New("cannot delete active recording")
)

const pollInterval = 15 * time.Second

const (
	// maxRecordingPaddingSeconds matches the cap applied to recording rules.
	maxRecordingPaddingSeconds = 3600
	// maxRecordingWindow bounds a directly created recording's start-to-stop span.
	maxRecordingWindow = 24 * time.Hour
	// maxOutputFilenameBytes keeps recording file names well under the 255-byte limit.
	maxOutputFilenameBytes = 200
)

// pausedRuleError marks airings parked by a paused rule (the datastore sets
// it and revives such rows when the rule resumes).
const pausedRuleError = "recording rule paused"

var (
	recordingRetryDelay = 2 * time.Second
	// recordingReadTimeout fails a stalled source read so the retry loop can
	// reconnect instead of ffmpeg hanging until the stop time.
	recordingReadTimeout = 15 * time.Second
	// recordingStopGrace is how long ffmpeg gets to exit after SIGINT before
	// it is killed.
	recordingStopGrace = 10 * time.Second
	execCommandContext = exec.CommandContext
)

type Service struct {
	repo           datastore.RecordingRepository
	rules          datastore.RecordingRuleRepository
	epg            ScheduleProvider
	channels       ChannelProvider
	epgoffset      func(string) time.Duration
	ffmpegPath     string
	outputDir      string
	remuxRecording func(string) error

	mu       sync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	running  bool
	wg       sync.WaitGroup
	active   map[string]context.CancelFunc
	ruleWake chan struct{}
	ruleMu   sync.Mutex

	// Commercial detection (comskip.go).
	comskipConfig   func() ComskipConfig
	comskipCached   ComskipConfig
	comskipCachedAt time.Time
	comskipQueue    chan string
	comskipQueued   map[string]bool    // in comskipQueue
	comskipFailures map[string]int     // failed analyses per recording since start
	comskipMissing  string             // the missing binary last reported
	comskipRunning  string             // the recording being analysed
	comskipStop     context.CancelFunc // stops that analysis

	// rowLocks serialise the changes to one recording: Cancel and Delete
	// against the recording goroutine's status changes and finalisation,
	// which would otherwise write back a stale copy (a cancelled recording
	// marked running again, a deleted file and path restored).
	rowMu    sync.Mutex
	rowLocks map[string]*rowLock

	// contents: recording ID -> *recordedContent, for running recordings that looked back in
	// their source's window (backfill.go).
	contents sync.Map
	// stops: recording ID -> *recordingStop, for running recordings (padding.go).
	stops sync.Map

	// Retention (retention.go).
	retention     datastore.RecordingRetentionRepository
	storageLimits func() StorageLimits
	defaultKeep   func() models.RecordingKeep
	diskFree      func(path string) (int64, bool)
	retentionWake chan struct{}
	retentionMu   sync.Mutex // held by a pass
	playMu        sync.Mutex
	playNotes     map[string]playbackNote

	// Held with retentionMu: the free-space deletions free space has yet to
	// follow, and when each retention warning was last logged.
	freeWait        *freeSpaceWait
	retentionWarned map[string]time.Time
	// The last pass's outcome, for StorageUsage.
	retentionState struct {
		sync.Mutex
		shortfall int64
		freeStuck bool
	}
}

type rowLock struct {
	mu   sync.Mutex
	refs int
}

// lockRecording locks one recording's row changes; call the returned func
// to unlock.
func (s *Service) lockRecording(id string) func() {
	s.rowMu.Lock()
	if s.rowLocks == nil {
		s.rowLocks = make(map[string]*rowLock)
	}
	l := s.rowLocks[id]
	if l == nil {
		l = &rowLock{}
		s.rowLocks[id] = l
	}
	l.refs++
	s.rowMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.rowMu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.rowLocks, id)
		}
		s.rowMu.Unlock()
	}
}

// statusIs tells whether the stored recording still has the status (the
// caller holds its row lock).
func (s *Service) statusIs(id string, status models.RecordingStatus) bool {
	latest, err := s.Get(id)
	return err == nil && latest.Status == status
}

func NewService(repo datastore.RecordingRepository, ffmpegPath, outputDir string) *Service {
	ffmpegPath = strings.TrimSpace(ffmpegPath)
	if strings.TrimSpace(outputDir) == "" {
		outputDir = filepath.Join("cache", "recordings")
	}
	return &Service{
		repo:           repo,
		ffmpegPath:     ffmpegPath,
		outputDir:      outputDir,
		active:         make(map[string]context.CancelFunc),
		ruleWake:       make(chan struct{}, 1),
		retentionWake:  make(chan struct{}, 1),
		remuxRecording: func(path string) error { return remuxRecordingTimestamps(ffmpegPath, path) },
	}
}

type ScheduleProvider interface {
	GetScheduleMultiple(channelIDs []string, start, end time.Time) map[string][]models.EPGProgram
}

type Channel struct {
	ID        string
	TvgID     string
	Name      string
	SourceURL string
}

type ChannelProvider interface {
	RecordingChannels(ctx context.Context, profileID string) ([]Channel, error)
}

func (s *Service) SetRuleRepository(repo datastore.RecordingRuleRepository) {
	s.rules = repo
}

func (s *Service) SetRuleProviders(epg ScheduleProvider, channels ChannelProvider, offset func(string) time.Duration) {
	s.epg = epg
	s.channels = channels
	s.epgoffset = offset
}

func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return nil
	}
	if err := os.MkdirAll(s.outputDir, 0o755); err != nil {
		return fmt.Errorf("create recordings dir: %w", err)
	}
	if _, err := s.repo.MarkStaleActiveAsFailed(context.Background(), time.Now().UTC()); err != nil {
		log.Printf("[recordings] failed to reconcile stale recordings: %v", err)
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.running = true
	s.wg.Add(1)
	go s.loop()
	if s.rules != nil {
		s.wg.Add(1)
		go s.ruleLoop()
	}
	if s.comskipQueue != nil {
		s.wg.Add(1)
		go s.comskipLoop(s.ctx)
	}
	if s.retention != nil {
		s.wg.Add(1)
		go s.retentionLoop()
	}
	return nil
}

func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return nil
	}
	s.cancel()
	s.running = false
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	s.runDueRecordings()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.runDueRecordings()
		}
	}
}

func (s *Service) ruleLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	s.expandEnabledRules()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.ruleWake:
			s.expandEnabledRules()
		case <-ticker.C:
			s.expandEnabledRules()
		}
	}
}

func (s *Service) List(filter models.RecordingListFilter) ([]models.Recording, error) {
	return s.repo.List(context.Background(), filter)
}

func (s *Service) Get(id string) (*models.Recording, error) {
	recording, err := s.repo.Get(context.Background(), strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	if recording == nil {
		return nil, ErrRecordingNotFound
	}
	return recording, nil
}

func (s *Service) CreateFromEPG(req models.CreateEPGRecordingRequest) (models.Recording, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = strings.TrimSpace(req.ChannelName)
	}
	return s.createRecording(models.RecordingTypeEPG, req.ProfileID, req.ChannelID, req.TvgID, req.ChannelName, title, req.Description, req.SourceURL, req.Start, req.Stop, req.PaddingBeforeSeconds, req.PaddingAfterSeconds)
}

func (s *Service) CreateTimeBlock(req models.CreateTimeBlockRecordingRequest) (models.Recording, error) {
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = strings.TrimSpace(req.ChannelName)
	}
	return s.createRecording(models.RecordingTypeTimeBlock, req.ProfileID, req.ChannelID, req.TvgID, req.ChannelName, title, req.Description, req.SourceURL, req.Start, req.Stop, req.PaddingBeforeSeconds, req.PaddingAfterSeconds)
}

func (s *Service) createRecording(kind models.RecordingType, userID, channelID, tvgID, channelName, title, description, sourceURL, startRaw, endRaw string, padBefore, padAfter int) (models.Recording, error) {
	userID = strings.TrimSpace(userID)
	channelID = strings.TrimSpace(channelID)
	channelName = strings.TrimSpace(channelName)
	sourceURL = strings.TrimSpace(sourceURL)
	title = strings.TrimSpace(title)
	description = strings.TrimSpace(description)
	if userID == "" {
		return models.Recording{}, ErrProfileRequired
	}
	if channelID == "" {
		return models.Recording{}, ErrChannelIDRequired
	}
	if channelName == "" {
		return models.Recording{}, ErrChannelNameRequired
	}
	if sourceURL == "" {
		return models.Recording{}, ErrSourceURLRequired
	}
	if strings.TrimSpace(startRaw) == "" {
		return models.Recording{}, ErrStartRequired
	}
	if strings.TrimSpace(endRaw) == "" {
		return models.Recording{}, ErrEndRequired
	}
	startAt, err := time.Parse(time.RFC3339, startRaw)
	if err != nil {
		return models.Recording{}, fmt.Errorf("parse start time: %w", err)
	}
	endAt, err := time.Parse(time.RFC3339, endRaw)
	if err != nil {
		return models.Recording{}, fmt.Errorf("parse end time: %w", err)
	}
	if !endAt.After(startAt) {
		return models.Recording{}, ErrInvalidTimeWindow
	}
	if endAt.Sub(startAt) > maxRecordingWindow {
		return models.Recording{}, ErrRecordingTooLong
	}
	if padBefore > maxRecordingPaddingSeconds || padAfter > maxRecordingPaddingSeconds {
		return models.Recording{}, ErrPaddingOutOfRange
	}
	now := time.Now().UTC()
	recording := models.Recording{
		ID:                   uuid.NewString(),
		UserID:               userID,
		Type:                 kind,
		Status:               models.RecordingStatusPending,
		ChannelID:            channelID,
		TvgID:                strings.TrimSpace(tvgID),
		ChannelName:          channelName,
		Title:                title,
		Description:          description,
		SourceURL:            sourceURL,
		StartAt:              startAt.UTC(),
		EndAt:                endAt.UTC(),
		PaddingBeforeSeconds: max(0, padBefore),
		PaddingAfterSeconds:  max(0, padAfter),
		Keep:                 models.RecordingKeep{Mode: models.RecordingKeepAll}, // until deleted
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if recording.Title == "" {
		recording.Title = recording.ChannelName
	}
	if kind == models.RecordingTypeEPG {
		recording.Guide = s.guideFor(userID, recording.TvgID, recording.StartAt, recording.Title)
	}
	if err := s.authorizeSource(&recording); err != nil {
		return models.Recording{}, err
	}
	if err := s.repo.Create(context.Background(), &recording); err != nil {
		return models.Recording{}, err
	}
	s.maybeStartRecordingImmediately(recording)
	return recording, nil
}

func (s *Service) maybeStartRecordingImmediately(recording models.Recording) {
	s.mu.Lock()
	running := s.running
	_, active := s.active[recording.ID]
	ctxReady := s.ctx != nil
	s.mu.Unlock()
	if !running || active || !ctxReady {
		return
	}

	startAt := recording.StartAt.Add(-time.Duration(recording.PaddingBeforeSeconds) * time.Second)
	if startAt.After(time.Now().UTC()) {
		return
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.startRecording(recording)
	}()
}

func (s *Service) Cancel(id string) error {
	defer s.lockRecording(id)()
	recording, err := s.Get(id)
	if err != nil {
		return err
	}
	return s.cancelLocked(recording)
}

func (s *Service) cancelLocked(recording *models.Recording) error {
	now := time.Now().UTC()
	switch recording.Status {
	case models.RecordingStatusCompleted, models.RecordingStatusFailed, models.RecordingStatusCancelled:
		return nil
	case models.RecordingStatusRunning, models.RecordingStatusStarting:
		recording.Status = models.RecordingStatusCancelled
		recording.ActualEndAt = &now
		recording.UpdatedAt = now
		recording.Error = ""
		if err := s.repo.Update(context.Background(), recording); err != nil {
			return err
		}
		s.mu.Lock()
		cancel := s.active[recording.ID]
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil
	default:
		recording.Status = models.RecordingStatusCancelled
		recording.ActualEndAt = &now
		recording.UpdatedAt = now
		recording.Error = ""
		return s.repo.Update(context.Background(), recording)
	}
}

var invalidFilenameChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)
