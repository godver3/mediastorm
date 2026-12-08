package playback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/config"
	"novastream/internal/database"
	"novastream/internal/dnscache"
	"novastream/internal/importer"
	"novastream/internal/integration"
	"novastream/internal/mediaresolve"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/nzbfetch"
	"novastream/internal/providerbreaker"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/demomedia"
	"novastream/services/usenetengine"

	"github.com/javi11/nzbparser"
)

type metadataService interface {
	ListDirectory(virtualPath string) ([]string, error)
	ListSubdirectories(virtualPath string) ([]string, error)
	GetFileMetadata(virtualPath string) (*metapb.FileMetadata, error)
}

// Service coordinates NZB validation and prepares backend-hosted playback streams.
type Service struct {
	demo        *demomedia.Catalog // demo mode: catalog links resolve to themselves
	cfg         *config.Manager
	httpClient  *http.Client
	debrid      *debrid.PlaybackService
	nzbSystem   *integration.NzbSystem
	metadataSvc metadataService

	externalMu     sync.Mutex
	externalJobs   map[int64]*externalUsenetJob
	externalByKey  map[string]int64
	externalClaims map[string]chan struct{}
	externalReady  map[string]*externalResolvedResult
	externalDone   map[int64]*externalResolvedResult
	externalNextID atomic.Int64

	// NZB fetch/process counters for diagnostics (atomic, safe for concurrent use).
	// Grep logs for [search-stats] to see totals during playback.
	nzbFetchCount   atomic.Int64 // NZB file downloads from indexers
	nzbProcessCount atomic.Int64 // NZB files sent for immediate processing
	providerBreaker *providerbreaker.Breaker
	// usenetHealth runs the cheap availability probe: a header/body-only
	// pass over a small sample of the NZB's segments that rejects releases whose
	// articles are missing from every enabled provider, run concurrently with the
	// full download+parse instead of gating it. Nil disables the probe.
	usenetHealth usenetHealthChecker
}

// usenetHealthChecker is the subset of the usenet service used for the
// pre-download availability probe. CheckHealthWithNZB parses the already-fetched
// NZB payload, samples first/middle/last payload segments and checks them across
// the enabled providers without downloading the release.
type usenetHealthChecker interface {
	CheckHealthWithNZB(ctx context.Context, candidate models.NZBResult, nzbBytes []byte, fileName string) (*models.NZBHealthCheck, error)
}

// ErrUsenetProbeRejected identifies releases rejected by the cheap
// availability probe. It deliberately wraps importer.ErrArticleUnavailable
// so existing article-unavailable handling (bad-stream marking, IsArticleUnavailable
// checks) keeps working, while callers can still tell a probe rejection apart
// from a full-download failure.
var ErrUsenetProbeRejected = fmt.Errorf("usenet availability probe rejected: %w", importer.ErrArticleUnavailable)

type externalUsenetJob struct {
	ID             int64
	EngineJobID    string
	Engine         config.UsenetEngineSettings
	SubmittedTitle string
	SourceNZBPath  string
	FileSize       int64
	CreatedAt      time.Time
	LastStatus     string
	LastError      string
	ReuseKey       string
	// UnknownSince marks when the engine first stopped knowing about this job
	// (absent from both queue and history). Reset by any known status.
	UnknownSince time.Time
	// Waiters counts resolve callers relying on this job (the submitter plus
	// each reuse). AbandonQueuedJob releases one; the last release of an
	// unfinished job cancels it on the engine so superseded prequeue losers
	// stop consuming the engine's NNTP connections.
	Waiters int
	// Hints carry the submitting request's episode target so a completed
	// season pack resolves to that episode rather than its largest file.
	Hints mediaresolve.SelectionHints
}

// externalUnknownJobGrace bounds how long a job may stay absent from the
// engine before it is treated as lost (e.g. the engine restarted and dropped its
// in-memory queue). Without this the job is polled — and reused by every retry —
// forever.
const externalUnknownJobGrace = 30 * time.Second

type externalResolvedResult struct {
	Resolution models.PlaybackResolution
	ResolvedAt time.Time
}

var (
	ErrQueueItemNotFound = errors.New("playback queue item not found")
	ErrQueueItemFailed   = errors.New("playback queue item failed")
	// ErrEpisodeNotInRelease reports that a release resolved but contains no
	// file for the requested episode (e.g. a pack missing that episode).
	ErrEpisodeNotInRelease = errors.New("directory contains no matching episode file")
)

const (
	externalQueueIDBase        int64 = 1_000_000_000
	externalResolutionCacheTTL       = 24 * time.Hour
)

func shortSHA256Bytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:12]
}

func externalUsenetReuseKey(engine config.UsenetEngineSettings, nzbBytes []byte) string {
	nzbSum := sha256.Sum256(nzbBytes)
	identity := strings.Join([]string{
		strings.ToLower(strings.TrimSpace(engine.Type)),
		strings.ToLower(strings.TrimRight(strings.TrimSpace(engine.BaseURL), "/")),
		strings.TrimSpace(engine.APIPath),
		strings.ToLower(strings.TrimSpace(engine.Category)),
		hex.EncodeToString(nzbSum[:]),
	}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func shortSHA256String(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return shortSHA256Bytes([]byte(value))
}

func shortHash(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= 12 {
		return value
	}
	return value[:12]
}

func safeURLForLog(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Sprintf("hash:%s", shortSHA256String(rawURL))
	}
	return fmt.Sprintf("%s hash:%s", requestsecurity.URLForLog(rawURL), shortSHA256String(rawURL))
}

// NewService returns a new playback service with a default HTTP client when one is not provided.
func NewService(cfg *config.Manager, nzbSystem *integration.NzbSystem, metadataSvc metadataService) *Service {
	transport := &http.Transport{
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 20, // Allow parallel NZB fetches from same indexer
		MaxConnsPerHost:     20,
		IdleConnTimeout:     90 * time.Second,
	}
	dnscache.ConfigureTransport(transport, dnscache.DefaultTTL)

	service := &Service{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout:   60 * time.Second,
			Transport: transport,
		},
		debrid:          debrid.NewPlaybackService(cfg, nil),
		nzbSystem:       nzbSystem,
		metadataSvc:     metadataSvc,
		externalJobs:    make(map[int64]*externalUsenetJob),
		externalByKey:   make(map[string]int64),
		externalClaims:  make(map[string]chan struct{}),
		externalReady:   make(map[string]*externalResolvedResult),
		externalDone:    make(map[int64]*externalResolvedResult),
		providerBreaker: providerbreaker.Shared(),
	}
	service.externalNextID.Store(externalQueueIDBase)
	return service
}

// SetUsenetHealthChecker wires the availability probe. When set, usenet
// candidates are segment-sampled concurrently with the full resolve, so dead or
// incomplete releases are cancelled and rejected cheaply. Nil (default) disables
// the probe.
func (s *Service) SetUsenetHealthChecker(checker usenetHealthChecker) {
	s.usenetHealth = checker
}

// SetDebridFullProber wires the shared media prober into the debrid resolver
// used by prequeue, including pre-resolved scraper results.
func (s *Service) SetDebridFullProber(prober debrid.PreResolvedFullProber) {
	if s == nil || s.debrid == nil {
		return
	}
	s.debrid.SetFullProber(prober)
}

// ResolveBatch resolves all requested episodes from one release. Debrid
// performs a single set of provider API calls; usenet imports the release once
// and selects each episode's file from it.
func (s *Service) ResolveBatch(ctx context.Context, candidate models.NZBResult, episodes []models.BatchEpisodeTarget) (*models.BatchResolveResponse, error) {
	if candidate.ServiceType != models.ServiceTypeDebrid {
		return s.resolveUsenetBatch(ctx, candidate, episodes)
	}
	if s.debrid == nil {
		return nil, fmt.Errorf("debrid service not configured")
	}
	return s.debrid.ResolveBatch(ctx, candidate, episodes)
}

// Resolve ingests the supplied NZB search result and returns a streaming path.
// SetDemoCatalog lets demo catalog results resolve straight to their files.
func (s *Service) SetDemoCatalog(catalog *demomedia.Catalog) {
	s.demo = catalog
}

func (s *Service) Resolve(ctx context.Context, candidate models.NZBResult) (*models.PlaybackResolution, error) {
	if s.demo != nil {
		if !demomedia.IsStreamPath(candidate.Link) {
			return nil, fmt.Errorf("demo mode only plays demo catalog sources")
		}
		return s.demo.Resolution(candidate.Link)
	}
	log.Printf("[playback] resolve start title=%q downloadURL=%q link=%q serviceType=%q", strings.TrimSpace(candidate.Title), safeURLForLog(candidate.DownloadURL), safeURLForLog(candidate.Link), candidate.ServiceType)

	// Route to debrid service if this is a debrid result
	if candidate.ServiceType == models.ServiceTypeDebrid {
		if s.debrid == nil {
			return nil, fmt.Errorf("debrid service not configured")
		}
		return s.debrid.Resolve(ctx, candidate)
	}

	// Otherwise, handle as usenet
	downloadURL := strings.TrimSpace(candidate.DownloadURL)
	if downloadURL == "" {
		downloadURL = strings.TrimSpace(candidate.Link)
	}
	if downloadURL == "" {
		return nil, fmt.Errorf("candidate is missing a download URL")
	}

	cfg, err := s.cfg.Load()
	if err != nil {
		log.Printf("[playback] warning: failed to load config: %v", err)
	}

	externalUsenetEnabled := externalUsenetEnabledForCandidate(cfg, candidate)
	downloadURLHash := shortSHA256String(downloadURL)
	if externalUsenetEnabled {
		log.Printf("[playback] resolved NZB cache lookup skipped for external usenet engine downloadURLHash=%q title=%q", downloadURLHash, strings.TrimSpace(candidate.Title))
	} else if s.nzbSystem != nil {
		log.Printf("[playback] resolved NZB cache lookup by download URL downloadURLHash=%q title=%q", downloadURLHash, strings.TrimSpace(candidate.Title))
		if entry, ok, cacheErr := s.nzbSystem.ImporterService().FindResolvedNZBByDownloadURL(ctx, downloadURL); cacheErr != nil {
			log.Printf("[playback] resolved NZB cache lookup failed downloadURLHash=%q: %v", downloadURLHash, cacheErr)
		} else if ok {
			sourceNZBPath := strings.TrimSpace(entry.FileName)
			if sourceNZBPath == "" {
				sourceNZBPath = strings.TrimSpace(candidate.Title)
			}
			log.Printf("[playback] resolved NZB cache hit before fetch downloadURLHash=%q nzbHash=%q storagePath=%q title=%q hits=%d", downloadURLHash, shortHash(entry.NZBHash), entry.StoragePath, entry.Title, entry.Hits)
			res, resErr := s.buildInternalPlaybackResolution(cfg, candidate, entry.StoragePath, sourceNZBPath, entry.FileSize, "healthy")
			if !errors.Is(resErr, errNoPlayableMediaFiles) {
				return res, resErr
			}
			log.Printf("[playback] cached import has no playable media; dropping it and re-importing downloadURLHash=%q nzbHash=%q storagePath=%q", downloadURLHash, shortHash(entry.NZBHash), entry.StoragePath)
			if delErr := s.nzbSystem.ImporterService().DeleteResolvedNZB(ctx, entry.Key); delErr != nil && !errors.Is(delErr, os.ErrNotExist) {
				log.Printf("[playback] failed to drop broken resolved NZB entry nzbHash=%q: %v", shortHash(entry.NZBHash), delErr)
			}
		} else {
			log.Printf("[playback] resolved NZB cache miss before fetch downloadURLHash=%q title=%q", downloadURLHash, strings.TrimSpace(candidate.Title))
		}
	} else {
		log.Printf("[playback] resolved NZB cache lookup unavailable downloadURLHash=%q nzbSystemConfigured=false title=%q", downloadURLHash, strings.TrimSpace(candidate.Title))
	}

	nzbBytes, fileName, err := s.fetchNZB(ctx, downloadURL, candidate)
	if err != nil {
		return nil, err
	}

	nzbHash := shortSHA256Bytes(nzbBytes)
	log.Printf("[playback] nzb fetched size=%d fileName=%q downloadURLHash=%q nzbHash=%q externalUsenet=%t", len(nzbBytes), fileName, downloadURLHash, nzbHash, externalUsenetEnabled)

	if res, err := s.resolveExternalUsenet(ctx, cfg, candidate, nzbBytes, fileName); err != nil {
		return nil, err
	} else if res != nil {
		return res, nil
	}

	if s.nzbSystem == nil {
		return nil, fmt.Errorf("NZB system not configured")
	}

	// Process NZB immediately without queuing
	service := s.nzbSystem.ImporterService()
	reusedCachedImport := service.HasResolvedNZB(ctx, nzbBytes)
	processNum := s.nzbProcessCount.Add(1)
	log.Printf("[search-stats] NZB process #%d started (fileName=%q, totals: fetches=%d, processes=%d)",
		processNum, fileName, s.nzbFetchCount.Load(), s.nzbProcessCount.Load())
	log.Printf("[playback] processing NZB immediately fileName=%q", fileName)

	// The availability probe runs CONCURRENTLY with the full resolve, not
	// before it: a healthy release pays zero added latency (the probe verdict is
	// simply discarded once the resolve succeeds), while a definitive
	// missing-segments verdict cancels the in-flight resolve and rejects the
	// release in seconds instead of after a multi-minute download attempt. The
	// probe stays fail-open: errors, timeouts and an absent verdict are
	// inconclusive and leave the resolve untouched. This is the debrid analog
	// (CheckInstantAvailability) done right for NNTP, where the check costs
	// real round-trips.
	resolveCtx, cancelResolve := context.WithCancel(ctx)
	defer cancelResolve()

	// Apply usenet resolution timeout if configured
	processCtx := resolveCtx
	if cfg.Streaming.UsenetResolutionTimeoutSec > 0 {
		var cancel context.CancelFunc
		processCtx, cancel = context.WithTimeout(resolveCtx, time.Duration(cfg.Streaming.UsenetResolutionTimeoutSec)*time.Second)
		defer cancel()
		log.Printf("[playback] usenet resolution timeout set to %d seconds", cfg.Streaming.UsenetResolutionTimeoutSec)
	}

	// Start the probe before the importer call so both begin from the same
	// moment; its context dies with the resolve (success, rejection, timeout).
	probe := s.startUsenetPreflight(processCtx, cfg, downloadURL, nzbBytes, fileName, candidate, externalUsenetEnabled)
	if probe != nil {
		defer probe.cancel()
	}

	storagePath, err := processNZBWithPreflight(processCtx, cancelResolve, probe, func() (string, error) {
		return service.ProcessNZBImmediatelyWithSource(processCtx, fileName, nzbBytes, importer.ResolvedNZBSource{
			DownloadURL: downloadURL,
			Title:       candidate.Title,
			Indexer:     candidate.Indexer,
			FileSize:    estimateNZBFileSize(nzbBytes),
		})
	})
	if err != nil {
		if errors.Is(err, ErrUsenetProbeRejected) {
			return nil, err
		}
		// The resolve failed; if the probe delivered (or is about to deliver) a
		// definitive rejection, surface that instead — it is the cheap, decisive
		// verdict (a dead release whose resolve happened to fail fast otherwise
		// looks like a transient failure and skips bad-stream marking).
		if probe != nil && preflightProbeRejectedAfter(probe, preflightVerdictGrace) {
			cancelResolve()
			return nil, ErrUsenetProbeRejected
		}
		if processCtx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("usenet resolution timed out after %d seconds", cfg.Streaming.UsenetResolutionTimeoutSec)
		}
		return nil, fmt.Errorf("process NZB immediately: %w", err)
	}

	// Success wins even if the probe concurrently reported missing segments: a
	// fully downloaded and indexed release is proof of availability (e.g. par2
	// repair of exactly the sampled articles). The deferred probe.cancel() tears
	// down any still-running probe connections.
	log.Printf("[playback] NZB processed successfully, storagePath=%q", storagePath)

	// If storagePath is a directory (multi-file NZB), find the best playable file within it
	finalPath, scanErr := s.selectMediaFromStoragePath(candidate, storagePath)
	if errors.Is(scanErr, errNoPlayableMediaFiles) {
		// Never keep an import without playable media in the resolved cache:
		// it would be reused, and fail the same way, on every later attempt.
		if forgetErr := service.ForgetResolvedNZB(ctx, nzbBytes); forgetErr != nil {
			log.Printf("[playback] failed to drop resolved import with no playable media storagePath=%q: %v", storagePath, forgetErr)
		} else {
			log.Printf("[playback] dropped resolved import with no playable media storagePath=%q reusedCachedImport=%t", storagePath, reusedCachedImport)
		}
		if reusedCachedImport && processCtx.Err() == nil {
			// The broken import came from the cache; import the NZB again once.
			log.Printf("[playback] re-importing NZB after broken cached import fileName=%q", fileName)
			storagePath, err = service.ProcessNZBImmediatelyWithSource(processCtx, fileName, nzbBytes, importer.ResolvedNZBSource{
				DownloadURL: downloadURL,
				Title:       candidate.Title,
				Indexer:     candidate.Indexer,
				FileSize:    estimateNZBFileSize(nzbBytes),
			})
			if err != nil {
				return nil, fmt.Errorf("process NZB immediately: %w", err)
			}
			finalPath, scanErr = s.selectMediaFromStoragePath(candidate, storagePath)
			if errors.Is(scanErr, errNoPlayableMediaFiles) {
				if forgetErr := service.ForgetResolvedNZB(ctx, nzbBytes); forgetErr != nil {
					log.Printf("[playback] failed to drop re-imported NZB with no playable media storagePath=%q: %v", storagePath, forgetErr)
				}
			}
		}
	}
	if scanErr != nil {
		return nil, scanErr
	}
	if isNonContentMediaPath(finalPath) {
		return nil, fmt.Errorf("resolved media path appears to be a sample/extras file: %s", path.Base(finalPath))
	}
	if err := s.validateResolvedMediaFile(finalPath, storagePath, candidate); err != nil {
		return nil, err
	}

	sourceNZBPath := strings.TrimSpace(fileName)
	return s.buildInternalPlaybackResolution(cfg, candidate, finalPath, sourceNZBPath, estimateNZBFileSize(nzbBytes), "healthy")
}

// errNoPlayableMediaFiles marks an import whose directory holds no playable
// video. For a resolved-cache import this means the cached import is broken
// (for example materialized by an importer bug since fixed) and must be
// dropped instead of reused on every attempt.
var errNoPlayableMediaFiles = errors.New("no playable media files found")

// selectMediaFromStoragePath returns storagePath itself for a single-file
// import, or the best playable file inside it when it is a directory.
func (s *Service) selectMediaFromStoragePath(candidate models.NZBResult, storagePath string) (string, error) {
	if s.metadataSvc == nil || !s.isLikelyDirectory(storagePath) {
		return storagePath, nil
	}
	log.Printf("[playback] storagePath appears to be a directory, scanning for media files: %q", storagePath)
	hints := buildSelectionHintsFromCandidate(candidate, storagePath)
	mediaFile, findErr := s.findBestMediaFile(storagePath, hints)
	if findErr != nil {
		return "", fmt.Errorf("directory contains no playable media files: %w", findErr)
	}
	if mediaFile == "" {
		return storagePath, nil
	}
	log.Printf("[playback] selected media file from directory: %q", mediaFile)
	return mediaFile, nil
}

type nzbProcessOutcome struct {
	storagePath string
	err         error
}

// processNZBWithPreflight lets a definitive missing-article verdict interrupt
// the full importer while it is still running. The previous implementation did
// not inspect the verdict until the synchronous importer returned, which made
// the advertised early rejection ineffective for the slow/dead releases it was
// intended to accelerate.
func processNZBWithPreflight(processCtx context.Context, cancelProcess context.CancelFunc, probe *preflightProbe, process func() (string, error)) (string, error) {
	if probe == nil {
		return process()
	}

	done := make(chan nzbProcessOutcome, 1)
	go func() {
		storagePath, err := process()
		done <- nzbProcessOutcome{storagePath: storagePath, err: err}
	}()

	select {
	case outcome := <-done:
		return outcome.storagePath, outcome.err
	case <-probe.rejected:
		// A completed successful import is stronger evidence than the sampled
		// probe. Prefer it if both outcomes became ready together; otherwise stop
		// the in-flight importer immediately and reject the candidate.
		select {
		case outcome := <-done:
			if outcome.err == nil {
				return outcome.storagePath, nil
			}
		default:
		}
		cancelProcess()
		return "", ErrUsenetProbeRejected
	case <-processCtx.Done():
		cancelProcess()
		return "", processCtx.Err()
	}
}

// PrepareTorrentCandidates enriches torrent-file-only debrid results with their
// metainfo hashes without changing candidate order.
func (s *Service) PrepareTorrentCandidates(ctx context.Context, candidates []models.NZBResult) []models.NZBResult {
	if s == nil || s.debrid == nil {
		return candidates
	}
	return s.debrid.PrepareTorrentCandidates(ctx, candidates)
}

// preflightVerdictGrace bounds how long a failed full resolve waits for a
// still-running probe verdict: a definitive rejection arriving within the grace
// window beats the resolve error (it is the cheap, decisive signal and feeds
// bad-stream marking); after the grace window the resolve error is surfaced.
// Only reached when the resolve failed faster than the probe — the common cases
// (healthy verdict or rejection while the resolve is still grinding) never wait.
const preflightVerdictGrace = 2 * time.Second

// preflightProbe is the availability probe running concurrently with the
// full resolve. rejected receives (buffered, never blocks) when the probe
// delivers a definitive missing-segments verdict; done closes when the probe
// goroutine exits (verdict known or aborted); cancel tears down the probe's
// context (and its NNTP connections) once the resolve outcome is decided.
type preflightProbe struct {
	rejected chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
}

// startUsenetPreflight launches the availability probe in the background and
// returns its handle, or nil when no probe applies (no checker wired, or the candidate
// is headed to an external usenet engine). The probe runs with its own budget
// (UsenetPreflightProbeSec) under parent, so it can never outlive the resolve
// attempt or its caller.
func (s *Service) startUsenetPreflight(parent context.Context, cfg config.Settings, downloadURL string, nzbBytes []byte, fileName string, candidate models.NZBResult, externalUsenetEnabled bool) *preflightProbe {
	if s.usenetHealth == nil || externalUsenetEnabled {
		return nil
	}
	probeCtx, cancel := context.WithCancel(parent)
	p := &preflightProbe{
		rejected: make(chan struct{}, 1),
		done:     make(chan struct{}),
		cancel:   cancel,
	}
	go func() {
		defer close(p.done)
		defer cancel()
		if s.probeUsenetAvailability(probeCtx, cfg, downloadURL, nzbBytes, fileName, candidate) {
			select {
			case p.rejected <- struct{}{}:
			default:
			}
		}
	}()
	return p
}

// preflightProbeRejectedAfter reports whether the probe rejected the release,
// waiting up to grace only while the probe is still running. When the probe has
// already finished without a rejection (healthy/inconclusive), it returns false
// immediately — a resolve failure is never delayed by a settled probe.
func preflightProbeRejectedAfter(p *preflightProbe, grace time.Duration) bool {
	select {
	case <-p.rejected:
		return true
	default:
	}
	select {
	case <-p.done:
		return false // settled without a rejection; none is coming
	case <-p.rejected:
		return true
	case <-time.After(grace):
	}
	select {
	case <-p.rejected:
		return true
	default:
		return false
	}
}

// probeUsenetAvailability runs the probe on an already-fetched NZB payload
// and reports whether the release should be rejected. Rejection is a definitive
// verdict only: at least one sampled segment is missing from every enabled
// provider. Anything inconclusive (checker error, no providers, budget timeout,
// healthy sample) returns false so the caller falls through to the full resolve
// — the probe must never reject a release it could not actually check.
func (s *Service) probeUsenetAvailability(ctx context.Context, cfg config.Settings, downloadURL string, nzbBytes []byte, fileName string, candidate models.NZBResult) bool {
	budget := time.Duration(cfg.Streaming.UsenetPreflightProbeSec) * time.Second
	if budget <= 0 {
		budget = 5 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	start := time.Now()
	result, err := s.usenetHealth.CheckHealthWithNZB(probeCtx, candidate, nzbBytes, fileName)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || probeCtx.Err() == context.DeadlineExceeded {
			log.Printf("[playback] availability probe inconclusive (budget %s) downloadURLHash=%q title=%q: %v — proceeding with full resolve", budget, shortSHA256String(downloadURL), strings.TrimSpace(candidate.Title), err)
		} else {
			log.Printf("[playback] availability probe inconclusive downloadURLHash=%q title=%q: %v — proceeding with full resolve", shortSHA256String(downloadURL), strings.TrimSpace(candidate.Title), err)
		}
		return false
	}
	if result == nil {
		log.Printf("[playback] availability probe inconclusive downloadURLHash=%q title=%q: probe returned nil result — proceeding with full resolve", shortSHA256String(downloadURL), strings.TrimSpace(candidate.Title))
		return false
	}
	if result.Healthy {
		log.Printf("[playback] availability probe healthy title=%q checked=%d total=%d sampled=%t probeMs=%d — proceeding with full resolve",
			strings.TrimSpace(candidate.Title), result.CheckedSegments, result.TotalSegments, result.Sampled, time.Since(start).Milliseconds())
		return false
	}
	log.Printf("[playback] availability probe REJECTED title=%q missing=%d checked=%d total=%d probeMs=%d downloadURLHash=%q",
		strings.TrimSpace(candidate.Title), len(result.MissingSegments), result.CheckedSegments, result.TotalSegments, time.Since(start).Milliseconds(), shortSHA256String(downloadURL))
	return true
}

func (s *Service) buildInternalPlaybackResolution(cfg config.Settings, candidate models.NZBResult, storagePath, sourceNZBPath string, fileSize int64, healthStatus string) (*models.PlaybackResolution, error) {
	finalPath := storagePath
	scanPath := storagePath
	needsScan := s.isLikelyDirectory(storagePath)
	if s.metadataSvc != nil && !needsScan && resolvedFileConflictsWithTargetEpisode(storagePath, candidate) {
		// Older resolved-cache entries may contain the arbitrary first file from
		// a season archive. Re-scan its containing directory so the requested
		// episode wins without requiring the NZB to be downloaded again.
		scanPath = path.Dir(storagePath)
		needsScan = true
		log.Printf("[playback] cached media file conflicts with target episode; rescanning directory: file=%q directory=%q", storagePath, scanPath)
	}
	if s.metadataSvc != nil && needsScan && path.Clean(scanPath) == "/" {
		// The WebDAV root contains files from every imported NZB. Searching it
		// for a matching SxxExx can silently substitute an unrelated show's
		// episode (for example, Monster S01E07 with The Studio S01E07).
		return nil, fmt.Errorf("refusing to select media from shared WebDAV root for %q", strings.TrimSpace(candidate.Title))
	}
	if s.metadataSvc != nil && needsScan {
		log.Printf("[playback] scanning storage directory for media files: %q", scanPath)
		hints := buildSelectionHintsFromCandidate(candidate, scanPath)
		mediaFile, findErr := s.findBestMediaFile(scanPath, hints)
		if findErr != nil {
			return nil, fmt.Errorf("directory contains no playable media files: %w", findErr)
		}
		if mediaFile != "" {
			finalPath = mediaFile
			log.Printf("[playback] selected media file from directory: %q", finalPath)
		}
	}
	if isNonContentMediaPath(finalPath) {
		return nil, fmt.Errorf("resolved media path appears to be a sample/extras file: %s", path.Base(finalPath))
	}
	if err := s.validateResolvedMediaFile(finalPath, storagePath, candidate); err != nil {
		return nil, err
	}
	if healthStatus == "" {
		healthStatus = "healthy"
	}

	webdavPath := fmt.Sprintf("%s%s", strings.TrimRight(cfg.WebDAV.Prefix, "/"), finalPath)
	resolution := &models.PlaybackResolution{
		HealthStatus:  healthStatus,
		FileSize:      fileSize,
		SourceNZBPath: sourceNZBPath,
		WebDAVPath:    webdavPath,
	}
	log.Printf("[playback] NZB processed and ready for playback, webdavPath=%q", webdavPath)
	return resolution, nil
}

func resolvedFileConflictsWithTargetEpisode(filePath string, candidate models.NZBResult) bool {
	// Indexers can use different season numbering than the metadata catalog
	// (Monster is indexed as S04 while the catalog exposes it as S01). If the
	// resolved file has an explicit code, compare against the selected release's
	// source-specific episode code instead of the catalog numbering.
	if releaseEpisode, ok := mediaresolve.ExtractEpisodeCode(candidate.Title); ok {
		return !mediaresolve.CandidateMatchesEpisode(filePath, releaseEpisode)
	}

	hints := buildSelectionHintsFromCandidate(candidate, path.Dir(filePath))
	if hints.TargetSeason <= 0 || hints.TargetEpisode <= 0 {
		return false
	}
	if mediaresolve.CandidateMatchesEpisode(filePath, mediaresolve.EpisodeCode{
		Season:  hints.TargetSeason,
		Episode: hints.TargetEpisode,
	}) {
		return false
	}
	if mediaresolve.CandidateMatchesEpisodeAlias(filePath, hints.AlternateEpisodes) {
		return false
	}
	if mediaresolve.CandidateMatchesSelectionAbsolute(filePath, hints) {
		return false
	}
	return true
}

// QueueStatus inspects the importer queue for the given ID and returns the current playback resolution state.
func (s *Service) QueueStatus(ctx context.Context, queueID int64) (*models.PlaybackResolution, error) {
	if res, handled, err := s.externalQueueStatus(ctx, queueID); handled {
		return res, err
	}
	if queueID >= externalQueueIDBase {
		return nil, ErrQueueItemNotFound
	}

	if s.nzbSystem == nil {
		return nil, fmt.Errorf("NZB system not configured")
	}

	importerSvc := s.nzbSystem.ImporterService()
	if importerSvc == nil {
		return nil, fmt.Errorf("importer service not configured")
	}

	queueItem, err := importerSvc.Database().Repository.GetQueueItem(queueID)
	if err != nil {
		return nil, fmt.Errorf("get queue item: %w", err)
	}
	if queueItem == nil {
		return nil, ErrQueueItemNotFound
	}

	meta := parseQueueMetadata(queueItem.Metadata)
	health := queueStatusToHealth(queueItem.Status)
	fileSize := int64(0)
	if queueItem.FileSize != nil {
		fileSize = *queueItem.FileSize
	}

	switch queueItem.Status {
	case database.QueueStatusFailed:
		errMsg := "unknown error"
		if queueItem.ErrorMessage != nil && strings.TrimSpace(*queueItem.ErrorMessage) != "" {
			errMsg = strings.TrimSpace(*queueItem.ErrorMessage)
		}
		return nil, fmt.Errorf("%w: %s", ErrQueueItemFailed, errMsg)
	case database.QueueStatusCompleted:
		resolution, err := s.buildResolutionFromCompletedItem(queueItem, meta)
		if err != nil {
			return nil, err
		}
		return resolution, nil
	default:
		res := &models.PlaybackResolution{
			QueueID:      queueItem.ID,
			HealthStatus: health,
			FileSize:     fileSize,
		}
		if strings.TrimSpace(meta.SourceNZBPath) != "" {
			res.SourceNZBPath = strings.TrimSpace(meta.SourceNZBPath)
		}
		return res, nil
	}
}

func (s *Service) resolveExternalUsenet(ctx context.Context, settings config.Settings, candidate models.NZBResult, nzbBytes []byte, fileName string) (*models.PlaybackResolution, error) {
	profileID := strings.TrimSpace(candidate.Attributes["profileId"])
	engines := usenetengine.EnabledEngines(settings, profileID)
	if len(engines) == 0 {
		return nil, nil
	}

	engineSettings := engines[0]
	engine, err := usenetengine.NewFromSettings(engineSettings, s.httpClient)
	if err != nil {
		return nil, fmt.Errorf("configure usenet engine %q: %w", engineSettings.Name, err)
	}

	category := strings.TrimSpace(engineSettings.Category)
	if candidateCategory := strings.TrimSpace(candidate.Attributes["category"]); candidateCategory != "" {
		category = candidateCategory
	}
	priority := strings.TrimSpace(engineSettings.Priority)

	submitNZB := nzbBytes
	submitFileName := fileName
	if strings.EqualFold(strings.TrimSpace(engineSettings.Type), "altmount") {
		submitNZB, submitFileName = prepareAltMountNZBSubmission(candidate, nzbBytes, fileName)
	}
	sourceNZBPath := strings.TrimSpace(submitFileName)
	fileSize := estimateNZBFileSize(submitNZB)
	reuseKey := externalUsenetReuseKey(engineSettings, submitNZB)
	hints := buildSelectionHintsFromCandidate(candidate, "")

	for {
		if res, ok := s.reuseExternalUsenetResolution(ctx, reuseKey, engineSettings, sourceNZBPath, fileSize); ok {
			if !externalResolutionConflictsWithTargetEpisode(res.WebDAVPath, candidate) {
				return res, nil
			}
			// The cached file was selected for another episode of the same
			// release (a season pack). Re-select inside the completed release
			// instead of resubmitting the NZB.
			log.Printf("[playback] external usenet cached resolution is for another episode; reselecting target=%q cached=%q", hints.TargetEpisodeCode, safeURLForLog(res.WebDAVPath))
			existingURL, found, err := s.findExistingExternalUsenetResolution(ctx, engineSettings, candidate, sourceNZBPath, hints)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, fmt.Errorf("%w: %s not found in completed release %q", ErrEpisodeNotInRelease, hints.TargetEpisodeCode, sourceNZBPath)
			}
			return &models.PlaybackResolution{
				WebDAVPath:    existingURL,
				HealthStatus:  "healthy",
				FileSize:      fileSize,
				SourceNZBPath: sourceNZBPath,
			}, nil
		}
		claimed, wait := s.claimExternalSubmission(reuseKey)
		if claimed {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wait:
		}
	}
	defer s.releaseExternalSubmission(reuseKey)

	existingURL, ok, err := s.findExistingExternalUsenetResolution(ctx, engineSettings, candidate, sourceNZBPath, hints)
	if err != nil {
		return nil, err
	}
	if ok {
		log.Printf("[playback] external usenet existing resolution found before submit engine=%q type=%q fileName=%q streamURL=%q; skipping NZB submit", engineSettings.Name, engineSettings.Type, submitFileName, safeURLForLog(existingURL))
		return &models.PlaybackResolution{
			WebDAVPath:    existingURL,
			HealthStatus:  "healthy",
			FileSize:      fileSize,
			SourceNZBPath: sourceNZBPath,
		}, nil
	}

	log.Printf("[playback] external usenet resolve path selected engine=%q type=%q profileID=%q title=%q fileName=%q nzbHash=%q category=%q", engineSettings.Name, engineSettings.Type, profileID, strings.TrimSpace(candidate.Title), submitFileName, shortSHA256Bytes(submitNZB), category)
	log.Printf("[playback] submitting NZB to external usenet engine name=%q type=%q fileName=%q", engineSettings.Name, engineSettings.Type, submitFileName)
	submit, err := engine.SubmitNZB(ctx, usenetengine.SubmitRequest{
		FileName: submitFileName,
		NZB:      submitNZB,
		Category: category,
		Priority: priority,
	})
	if err != nil {
		return nil, fmt.Errorf("submit NZB to external usenet engine: %w", err)
	}

	queueID := s.externalNextID.Add(1)
	if queueID <= 0 {
		queueID = s.externalNextID.Add(1)
	}

	s.externalMu.Lock()
	existingExternalJobs := len(s.externalJobs)
	s.externalJobs[queueID] = &externalUsenetJob{
		ID:             queueID,
		EngineJobID:    submit.JobID,
		Engine:         engineSettings,
		SubmittedTitle: strings.TrimSpace(candidate.Title),
		SourceNZBPath:  sourceNZBPath,
		FileSize:       fileSize,
		CreatedAt:      time.Now(),
		LastStatus:     string(usenetengine.StatusQueued),
		ReuseKey:       reuseKey,
		Hints:          hints,
		Waiters:        1,
	}
	s.externalByKey[reuseKey] = queueID
	s.externalMu.Unlock()

	log.Printf("[playback] external usenet job queued queueID=%d engineJobID=%q engine=%q type=%q fileName=%q nzbHash=%q inMemoryJobsBefore=%d note=%q", queueID, submit.JobID, engine.Name(), engineSettings.Type, submitFileName, shortSHA256Bytes(submitNZB), existingExternalJobs, "external jobs are tracked in memory until completion; resolved NZB cache is not written on submit")
	return &models.PlaybackResolution{
		QueueID:       queueID,
		HealthStatus:  "queued",
		FileSize:      fileSize,
		SourceNZBPath: sourceNZBPath,
	}, nil
}

func (s *Service) reuseExternalUsenetResolution(ctx context.Context, reuseKey string, engine config.UsenetEngineSettings, sourceNZBPath string, fileSize int64) (*models.PlaybackResolution, bool) {
	now := time.Now()
	s.externalMu.Lock()
	if cached := s.externalReady[reuseKey]; cached != nil {
		if now.Sub(cached.ResolvedAt) <= externalResolutionCacheTTL {
			resolution := cached.Resolution
			s.externalMu.Unlock()
			if s.externalWebDAVURLExists(ctx, engine, resolution.WebDAVPath) {
				resolution.QueueID = 0
				log.Printf("[playback] external usenet completed resolution cache hit reuseKey=%q sourceNZB=%q streamURL=%q", shortHash(reuseKey), sourceNZBPath, safeURLForLog(resolution.WebDAVPath))
				return &resolution, true
			}
			s.externalMu.Lock()
			if current := s.externalReady[reuseKey]; current == cached {
				delete(s.externalReady, reuseKey)
			}
			s.externalMu.Unlock()
			log.Printf("[playback] external usenet completed resolution cache stale reuseKey=%q sourceNZB=%q", shortHash(reuseKey), sourceNZBPath)
			return nil, false
		}
		delete(s.externalReady, reuseKey)
	}
	if queueID := s.externalByKey[reuseKey]; queueID > 0 {
		if job := s.externalJobs[queueID]; job != nil {
			job.Waiters++
			resolution := &models.PlaybackResolution{
				QueueID:       queueID,
				HealthStatus:  firstNonEmpty(job.LastStatus, string(usenetengine.StatusQueued)),
				FileSize:      firstPositiveInt64(job.FileSize, fileSize),
				SourceNZBPath: firstNonEmpty(job.SourceNZBPath, sourceNZBPath),
			}
			s.externalMu.Unlock()
			log.Printf("[playback] external usenet active job reused reuseKey=%q queueID=%d engineJobID=%q sourceNZB=%q", shortHash(reuseKey), queueID, job.EngineJobID, resolution.SourceNZBPath)
			return resolution, true
		}
		delete(s.externalByKey, reuseKey)
	}
	s.externalMu.Unlock()
	return nil, false
}

func (s *Service) claimExternalSubmission(reuseKey string) (bool, <-chan struct{}) {
	s.externalMu.Lock()
	defer s.externalMu.Unlock()
	if wait := s.externalClaims[reuseKey]; wait != nil {
		return false, wait
	}
	wait := make(chan struct{})
	s.externalClaims[reuseKey] = wait
	return true, wait
}

func (s *Service) releaseExternalSubmission(reuseKey string) {
	s.externalMu.Lock()
	wait := s.externalClaims[reuseKey]
	delete(s.externalClaims, reuseKey)
	if wait != nil {
		close(wait)
	}
	s.externalMu.Unlock()
}

func (s *Service) rememberExternalResolution(job *externalUsenetJob, resolution *models.PlaybackResolution) {
	if job == nil || resolution == nil || strings.TrimSpace(resolution.WebDAVPath) == "" {
		return
	}
	copyResolution := *resolution
	entry := &externalResolvedResult{Resolution: copyResolution, ResolvedAt: time.Now()}
	s.externalMu.Lock()
	s.externalDone[job.ID] = entry
	if job.ReuseKey != "" {
		s.externalReady[job.ReuseKey] = entry
	}
	s.externalMu.Unlock()
}

// ResolveExternalUsenetForProbe resolves an external-engine Usenet candidate to
// the same WebDAV stream URL used for playback, without creating a playback
// queue item. The returned authHeader is suitable for ffprobe's -headers flag.
func (s *Service) ResolveExternalUsenetForProbe(ctx context.Context, candidate models.NZBResult, nzbBytes []byte, fileName string) (streamURL string, authHeader string, handled bool, err error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return "", "", false, fmt.Errorf("load settings: %w", err)
	}
	profileID := strings.TrimSpace(candidate.Attributes["profileId"])
	engines := usenetengine.EnabledEngines(settings, profileID)
	if len(engines) == 0 {
		return "", "", false, nil
	}

	engineSettings := engines[0]
	engine, err := usenetengine.NewFromSettings(engineSettings, s.httpClient)
	if err != nil {
		return "", "", true, fmt.Errorf("configure usenet engine %q: %w", engineSettings.Name, err)
	}

	category := strings.TrimSpace(engineSettings.Category)
	if candidateCategory := strings.TrimSpace(candidate.Attributes["category"]); candidateCategory != "" {
		category = candidateCategory
	}
	priority := strings.TrimSpace(engineSettings.Priority)

	submitNZB := nzbBytes
	submitFileName := fileName
	if strings.EqualFold(strings.TrimSpace(engineSettings.Type), "altmount") {
		submitNZB, submitFileName = prepareAltMountNZBSubmission(candidate, nzbBytes, fileName)
	}
	sourceNZBPath := strings.TrimSpace(submitFileName)
	hints := buildSelectionHintsFromCandidate(candidate, "")

	existingURL, ok, err := s.findExistingExternalUsenetResolution(ctx, engineSettings, candidate, sourceNZBPath, hints)
	if err != nil {
		return "", "", true, err
	}
	if ok {
		log.Printf("[playback] external usenet probe existing resolution found engine=%q type=%q fileName=%q streamURL=%q", engineSettings.Name, engineSettings.Type, submitFileName, safeURLForLog(existingURL))
		return existingURL, externalWebDAVAuthHeader(engineSettings), true, nil
	}

	log.Printf("[playback] external usenet probe submitting NZB engine=%q type=%q profileID=%q title=%q fileName=%q nzbHash=%q category=%q", engineSettings.Name, engineSettings.Type, profileID, strings.TrimSpace(candidate.Title), submitFileName, shortSHA256Bytes(submitNZB), category)
	submit, err := engine.SubmitNZB(ctx, usenetengine.SubmitRequest{
		FileName: submitFileName,
		NZB:      submitNZB,
		Category: category,
		Priority: priority,
	})
	if err != nil {
		return "", "", true, fmt.Errorf("submit NZB to external usenet engine: %w", err)
	}

	timeout := 300 * time.Second
	if engineSettings.TimeoutSeconds > 0 {
		timeout = time.Duration(engineSettings.TimeoutSeconds) * time.Second
	}
	pollInterval := 2 * time.Second
	if engineSettings.PollIntervalSeconds > 0 {
		pollInterval = time.Duration(engineSettings.PollIntervalSeconds) * time.Second
	}

	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	// The probe owns this job outright: if it exits without a stream URL
	// (superseded, timed out, failed), cancel the job on the engine.
	defer func() {
		if streamURL == "" {
			go s.deleteEngineJob(engineSettings, submit.JobID, fmt.Sprintf("probe abandoned title=%q", strings.TrimSpace(candidate.Title)))
		}
	}()

	for {
		status, statusErr := engine.Status(pollCtx, submit.JobID)
		if statusErr != nil {
			return "", "", true, fmt.Errorf("poll external usenet engine: %w", statusErr)
		}
		if status == nil {
			status = &usenetengine.JobStatus{JobID: submit.JobID, Status: usenetengine.StatusUnknown}
		}

		statusFileName := strings.TrimSpace(status.FileName)
		statusFileNameMatchesSubmission := statusFileName == "" || externalReleaseNameMatchesSubmitted(statusFileName, strings.TrimSpace(candidate.Title), sourceNZBPath)
		log.Printf("[playback] external usenet probe status engineJobID=%q engine=%q type=%q status=%q rawStatus=%q title=%q sourceNZB=%q statusFileName=%q output=%q", submit.JobID, engineSettings.Name, engineSettings.Type, status.Status, status.RawStatus, strings.TrimSpace(candidate.Title), sourceNZBPath, statusFileName, status.OutputPath)

		switch status.Status {
		case usenetengine.StatusFailed:
			errMsg := strings.TrimSpace(status.Error)
			if errMsg == "" {
				errMsg = strings.TrimSpace(status.RawStatus)
			}
			if errMsg == "" {
				errMsg = "external usenet engine reported failure"
			}
			return "", "", true, fmt.Errorf("%w: %s", ErrQueueItemFailed, errMsg)
		case usenetengine.StatusCompleted:
			if statusFileNameMatchesSubmission && externalOutputPathMatchesSubmitted(engineSettings.Type, status.OutputPath, strings.TrimSpace(candidate.Title), sourceNZBPath) {
				resolvedURL, resolveErr := s.resolveExternalWebDAVStream(pollCtx, engineSettings, status.OutputPath, hints)
				if resolveErr != nil {
					return "", "", true, resolveErr
				}
				if resolvedURL != "" {
					return resolvedURL, externalWebDAVAuthHeader(engineSettings), true, nil
				}
			}
			fallbackURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(pollCtx, engineSettings, strings.TrimSpace(candidate.Title), sourceNZBPath, hints)
			if fallbackErr != nil {
				return "", "", true, fallbackErr
			}
			if ok {
				return fallbackURL, externalWebDAVAuthHeader(engineSettings), true, nil
			}
		default:
			fallbackURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(pollCtx, engineSettings, strings.TrimSpace(candidate.Title), sourceNZBPath, hints)
			// A still-running job may not have written the target episode yet.
			if fallbackErr != nil && !errors.Is(fallbackErr, ErrEpisodeNotInRelease) {
				return "", "", true, fallbackErr
			}
			if ok && fallbackErr == nil {
				return fallbackURL, externalWebDAVAuthHeader(engineSettings), true, nil
			}
		}

		select {
		case <-pollCtx.Done():
			return "", "", true, fmt.Errorf("external usenet probe timed out waiting for completion: %w", pollCtx.Err())
		case <-ticker.C:
		}
	}
}

func (s *Service) externalQueueStatus(ctx context.Context, queueID int64) (*models.PlaybackResolution, bool, error) {
	s.externalMu.Lock()
	job := s.externalJobs[queueID]
	completed := s.externalDone[queueID]
	if completed != nil && time.Since(completed.ResolvedAt) > externalResolutionCacheTTL {
		delete(s.externalDone, queueID)
		completed = nil
	}
	s.externalMu.Unlock()
	if job == nil {
		if completed != nil {
			res := completed.Resolution
			return &res, true, nil
		}
		return nil, false, nil
	}

	engine, err := usenetengine.NewFromSettings(job.Engine, s.httpClient)
	if err != nil {
		return nil, true, fmt.Errorf("configure usenet engine %q: %w", job.Engine.Name, err)
	}
	status, err := engine.Status(ctx, job.EngineJobID)
	if err != nil {
		s.rememberExternalJobError(queueID, err)
		// A status request can fail transiently while the engine continues
		// processing the submitted NZB. Returning the error makes prequeue treat
		// the candidate as failed and submit the next release, which can leave
		// several live jobs resolving to duplicate WebDAV entries. Keep the
		// existing job pending; only an explicit terminal failure status below
		// should allow candidate fallback.
		log.Printf("[playback] external usenet status poll failed; keeping existing job pending queueID=%d engineJobID=%q engine=%q type=%q error=%v",
			queueID, job.EngineJobID, job.Engine.Name, job.Engine.Type, err)
		return &models.PlaybackResolution{
			QueueID:       queueID,
			HealthStatus:  firstNonEmpty(job.LastStatus, "processing"),
			FileSize:      job.FileSize,
			SourceNZBPath: strings.TrimSpace(job.SourceNZBPath),
		}, true, nil
	}
	if status == nil {
		status = &usenetengine.JobStatus{JobID: job.EngineJobID, Status: usenetengine.StatusUnknown}
	}

	health := externalHealthStatus(status.Status)
	fileSize := firstPositiveInt64(status.SizeBytes, job.FileSize)
	sourceNZBPath := strings.TrimSpace(job.SourceNZBPath)
	if sourceNZBPath == "" {
		sourceNZBPath = strings.TrimSpace(status.FileName)
	}
	statusFileName := strings.TrimSpace(status.FileName)
	statusFileNameMatchesSubmission := statusFileName == "" || externalStatusFileNameMatchesSubmission(job.Engine.Type, statusFileName, job.SubmittedTitle, sourceNZBPath)
	log.Printf("[playback] external usenet status queueID=%d engineJobID=%q engine=%q type=%q status=%q rawStatus=%q submitted=%q sourceNZB=%q statusFileName=%q output=%q fileSize=%d", queueID, job.EngineJobID, job.Engine.Name, job.Engine.Type, status.Status, status.RawStatus, job.SubmittedTitle, sourceNZBPath, statusFileName, status.OutputPath, fileSize)

	unknownFor := time.Duration(0)
	s.externalMu.Lock()
	if existing := s.externalJobs[queueID]; existing != nil {
		if status.Status == usenetengine.StatusUnknown {
			if existing.UnknownSince.IsZero() {
				existing.UnknownSince = time.Now()
			}
			unknownFor = time.Since(existing.UnknownSince)
		} else {
			existing.UnknownSince = time.Time{}
		}
		existing.LastStatus = health
		existing.LastError = status.Error
		if fileSize > 0 {
			existing.FileSize = fileSize
		}
		if statusFileName != "" && statusFileNameMatchesSubmission {
			existing.SourceNZBPath = statusFileName
		}
	}
	s.externalMu.Unlock()

	if unknownFor > externalUnknownJobGrace {
		log.Printf("[playback] external usenet job lost by engine queueID=%d engineJobID=%q engine=%q unknownFor=%s; dropping job so the next attempt resubmits",
			queueID, job.EngineJobID, job.Engine.Name, unknownFor.Round(time.Second))
		s.deleteExternalJob(queueID)
		return nil, true, fmt.Errorf("%w: engine %q no longer reports job %s", ErrQueueItemFailed, job.Engine.Name, job.EngineJobID)
	}

	switch status.Status {
	case usenetengine.StatusFailed:
		errMsg := strings.TrimSpace(status.Error)
		if errMsg == "" {
			errMsg = strings.TrimSpace(status.RawStatus)
		}
		if errMsg == "" {
			errMsg = "external usenet engine reported failure"
		}
		s.deleteExternalJob(queueID)
		return nil, true, fmt.Errorf("%w: %s", ErrQueueItemFailed, errMsg)
	case usenetengine.StatusCompleted:
		if !statusFileNameMatchesSubmission {
			log.Printf("[playback] external usenet status filename mismatch queueID=%d engineJobID=%q submitted=%q sourceNZB=%q statusFileName=%q; ignoring status filename",
				queueID, job.EngineJobID, job.SubmittedTitle, sourceNZBPath, statusFileName)
		}
		streamURL := ""
		if statusFileNameMatchesSubmission && externalOutputPathMatchesSubmitted(job.Engine.Type, status.OutputPath, job.SubmittedTitle, sourceNZBPath) {
			var urlErr error
			streamURL, urlErr = s.resolveExternalWebDAVStream(ctx, job.Engine, status.OutputPath, job.Hints)
			if urlErr != nil {
				return nil, true, urlErr
			}
		}
		if streamURL == "" {
			log.Printf("[playback] external usenet completed output not bound to submitted release queueID=%d engineJobID=%q submitted=%q sourceNZB=%q statusFileName=%q output=%q; probing exact WebDAV fallback",
				queueID, job.EngineJobID, job.SubmittedTitle, sourceNZBPath, statusFileName, status.OutputPath)
			if fallbackURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(ctx, job.Engine, job.SubmittedTitle, sourceNZBPath, job.Hints); fallbackErr != nil {
				return nil, true, fallbackErr
			} else if ok {
				log.Printf("[playback] external usenet completed via fallback queueID=%d engineJobID=%q sourceNZB=%q streamURL=%q; deleting in-memory job without writing resolved NZB cache", queueID, job.EngineJobID, sourceNZBPath, safeURLForLog(fallbackURL))
				resolution := &models.PlaybackResolution{
					QueueID:       queueID,
					WebDAVPath:    fallbackURL,
					HealthStatus:  "healthy",
					FileSize:      fileSize,
					SourceNZBPath: sourceNZBPath,
				}
				s.rememberExternalResolution(job, resolution)
				s.deleteExternalJob(queueID)
				return resolution, true, nil
			}
			return &models.PlaybackResolution{
				QueueID:       queueID,
				HealthStatus:  "processing",
				FileSize:      fileSize,
				SourceNZBPath: sourceNZBPath,
			}, true, nil
		}
		log.Printf("[playback] external usenet completed queueID=%d engineJobID=%q sourceNZB=%q streamURL=%q; deleting in-memory job without writing resolved NZB cache", queueID, job.EngineJobID, sourceNZBPath, safeURLForLog(streamURL))
		resolution := &models.PlaybackResolution{
			QueueID:       queueID,
			WebDAVPath:    streamURL,
			HealthStatus:  "healthy",
			FileSize:      fileSize,
			SourceNZBPath: sourceNZBPath,
		}
		s.rememberExternalResolution(job, resolution)
		s.deleteExternalJob(queueID)
		return resolution, true, nil
	default:
		// A still-running job may not have written the target episode yet, so
		// a pack without it is not terminal here.
		if streamURL, ok, fallbackErr := s.resolveExternalWebDAVFallback(ctx, job.Engine, job.SubmittedTitle, sourceNZBPath, job.Hints); fallbackErr != nil && !errors.Is(fallbackErr, ErrEpisodeNotInRelease) {
			return nil, true, fallbackErr
		} else if ok && fallbackErr == nil {
			log.Printf("[playback] external usenet fallback found before terminal status queueID=%d engineJobID=%q sourceNZB=%q streamURL=%q; deleting in-memory job without writing resolved NZB cache", queueID, job.EngineJobID, sourceNZBPath, safeURLForLog(streamURL))
			resolution := &models.PlaybackResolution{
				QueueID:       queueID,
				WebDAVPath:    streamURL,
				HealthStatus:  "healthy",
				FileSize:      fileSize,
				SourceNZBPath: sourceNZBPath,
			}
			s.rememberExternalResolution(job, resolution)
			s.deleteExternalJob(queueID)
			return resolution, true, nil
		}
		return &models.PlaybackResolution{
			QueueID:       queueID,
			HealthStatus:  health,
			FileSize:      fileSize,
			SourceNZBPath: sourceNZBPath,
		}, true, nil
	}
}

func externalReleaseNameMatchesSubmitted(value, submittedTitle, sourceNZBPath string) bool {
	candidate := externalReleaseName(value)
	if candidate == "" {
		return false
	}
	for _, releaseName := range externalFallbackReleaseNames(submittedTitle, sourceNZBPath) {
		if strings.EqualFold(candidate, releaseName) {
			return true
		}
	}
	return false
}

var altMountJobPrefixPattern = regexp.MustCompile(`^\d+-`)

func externalStatusFileNameMatchesSubmission(engineType, value, submittedTitle, sourceNZBPath string) bool {
	if externalReleaseNameMatchesSubmitted(value, submittedTitle, sourceNZBPath) {
		return true
	}
	if !strings.EqualFold(strings.TrimSpace(engineType), "altmount") {
		return false
	}
	base := path.Base(strings.TrimSpace(value))
	stripped := altMountJobPrefixPattern.ReplaceAllString(base, "")
	return stripped != base && externalReleaseNameMatchesSubmitted(stripped, submittedTitle, sourceNZBPath)
}

func externalOutputPathMatchesSubmitted(engineType, outputPath, submittedTitle, sourceNZBPath string) bool {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" {
		return false
	}
	// A remote mediastorm engine reports the storage path of the exact job we
	// submitted (job IDs are random and per submission); its release folders are
	// prefixed with an import ID, so release-name matching does not apply.
	if isMediastormEngineType(engineType) {
		return true
	}
	for _, releaseName := range externalFallbackReleaseNames(submittedTitle, sourceNZBPath) {
		if externalPathHasExactRelease(outputPath, releaseName) {
			return true
		}
		if isNZBDavEngineType(engineType) && externalPathHasNZBDavDuplicateRelease(outputPath, releaseName) {
			return true
		}
	}
	return false
}

func isMediastormEngineType(engineType string) bool {
	return strings.EqualFold(strings.TrimSpace(engineType), "mediastorm")
}

func isNZBDavEngineType(engineType string) bool {
	switch strings.ToLower(strings.TrimSpace(engineType)) {
	case "nzbdav", "nzbdavex":
		return true
	default:
		return false
	}
}

func externalPathHasNZBDavDuplicateRelease(rawPath, releaseName string) bool {
	releaseName = strings.TrimSpace(releaseName)
	if releaseName == "" {
		return false
	}
	pathText := strings.TrimSpace(rawPath)
	if parsed, err := url.Parse(pathText); err == nil && parsed.Path != "" {
		pathText = parsed.Path
	}
	if decoded, err := url.PathUnescape(pathText); err == nil {
		pathText = decoded
	}
	for _, segment := range strings.Split(strings.Trim(pathText, "/"), "/") {
		segment = strings.TrimSpace(segment)
		idx := strings.LastIndex(segment, " (")
		if idx <= 0 || !strings.EqualFold(segment[:idx], releaseName) {
			continue
		}
		suffix := segment[idx:]
		if !strings.HasSuffix(suffix, ")") {
			continue
		}
		n, err := strconv.Atoi(suffix[2 : len(suffix)-1])
		if err == nil && n > 0 {
			return true
		}
	}
	return false
}

func externalPathHasExactRelease(rawPath, releaseName string) bool {
	releaseName = strings.TrimSpace(releaseName)
	if releaseName == "" {
		return false
	}
	pathText := strings.TrimSpace(rawPath)
	if parsed, err := url.Parse(pathText); err == nil && parsed.Path != "" {
		pathText = parsed.Path
	}
	if decoded, err := url.PathUnescape(pathText); err == nil {
		pathText = decoded
	}
	pathText = strings.Trim(pathText, "/")
	for _, segment := range strings.Split(pathText, "/") {
		segment = strings.TrimSpace(segment)
		if strings.EqualFold(segment, releaseName) {
			return true
		}
		if strings.EqualFold(externalReleaseName(segment), releaseName) {
			return true
		}
	}
	return false
}

func externalReleaseName(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if parsed, err := url.Parse(value); err == nil && parsed.Path != "" {
		value = path.Base(strings.TrimRight(parsed.Path, "/"))
	} else {
		value = path.Base(strings.TrimRight(value, "/"))
	}
	if decoded, err := url.PathUnescape(value); err == nil {
		value = decoded
	}
	value = stripDuplicateReleaseSuffix(value)
	for {
		ext := path.Ext(value)
		if ext == "" {
			break
		}
		lowerExt := strings.ToLower(ext)
		if lowerExt != ".nzb" {
			if _, ok := playableExtensionPriority[lowerExt]; !ok {
				break
			}
		}
		value = strings.TrimSuffix(value, ext)
		value = stripDuplicateReleaseSuffix(value)
	}
	return strings.TrimSpace(value)
}

func (s *Service) rememberExternalJobError(queueID int64, err error) {
	s.externalMu.Lock()
	defer s.externalMu.Unlock()
	if job := s.externalJobs[queueID]; job != nil && err != nil {
		job.LastError = err.Error()
	}
}

// externalAbandonTimeout bounds the engine delete sent for an abandoned job.
const externalAbandonTimeout = 10 * time.Second

// AbandonQueuedJob releases one waiter on an external usenet queue job whose
// caller gave up before it produced a stream (superseded prequeue candidate,
// timeout, error). When no waiter remains and the job is still tracked as
// unfinished, it is dropped locally and deleted on the engine, which cancels
// the import there. Unknown or already-finished queue IDs are a no-op.
func (s *Service) AbandonQueuedJob(queueID int64) {
	if s == nil || queueID <= 0 {
		return
	}
	s.externalMu.Lock()
	job := s.externalJobs[queueID]
	if job == nil {
		s.externalMu.Unlock()
		return
	}
	job.Waiters--
	if job.Waiters > 0 {
		s.externalMu.Unlock()
		return
	}
	if job.ReuseKey != "" && s.externalByKey[job.ReuseKey] == queueID {
		delete(s.externalByKey, job.ReuseKey)
	}
	delete(s.externalJobs, queueID)
	engineSettings, engineJobID, title := job.Engine, job.EngineJobID, job.SubmittedTitle
	s.externalMu.Unlock()

	go s.deleteEngineJob(engineSettings, engineJobID, fmt.Sprintf("abandoned queueID=%d title=%q", queueID, title))
}

// deleteEngineJob cancels/removes a job on an external usenet engine. It runs
// detached from the abandoning caller's (already cancelled) context.
func (s *Service) deleteEngineJob(engineSettings config.UsenetEngineSettings, engineJobID, reason string) {
	if strings.TrimSpace(engineJobID) == "" {
		return
	}
	engine, err := usenetengine.NewFromSettings(engineSettings, s.httpClient)
	if err != nil {
		log.Printf("[playback] external usenet cancel skipped engineJobID=%q engine=%q: %v", engineJobID, engineSettings.Name, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), externalAbandonTimeout)
	defer cancel()
	if err := engine.Delete(ctx, engineJobID); err != nil {
		log.Printf("[playback] external usenet cancel failed engineJobID=%q engine=%q %s: %v", engineJobID, engineSettings.Name, reason, err)
		return
	}
	log.Printf("[playback] external usenet job cancelled engineJobID=%q engine=%q %s", engineJobID, engineSettings.Name, reason)
}

func (s *Service) deleteExternalJob(queueID int64) {
	s.externalMu.Lock()
	if job := s.externalJobs[queueID]; job != nil && job.ReuseKey != "" {
		if existingID := s.externalByKey[job.ReuseKey]; existingID == queueID {
			delete(s.externalByKey, job.ReuseKey)
		}
	}
	delete(s.externalJobs, queueID)
	s.externalMu.Unlock()
}

func externalHealthStatus(status usenetengine.Status) string {
	switch status {
	case usenetengine.StatusQueued:
		return "queued"
	case usenetengine.StatusProcessing:
		return "processing"
	case usenetengine.StatusCompleted:
		return "healthy"
	case usenetengine.StatusFailed:
		return "failed"
	default:
		return "processing"
	}
}

func (s *Service) resolveExternalWebDAVStream(ctx context.Context, engine config.UsenetEngineSettings, outputPath string, hints mediaresolve.SelectionHints) (string, error) {
	streamURL, err := externalWebDAVURL(engine, outputPath)
	if err != nil {
		return "", err
	}
	// A release titled "Foo.S01E01...mkv" gets a job folder whose name ends in
	// ".mkv", so the extension alone can't tell a file from a directory.
	looksPlayable := isExternalPlayableURL(streamURL) && !s.isExternalWebDAVCollection(ctx, engine, streamURL)
	if looksPlayable && !isNonContentMediaPath(streamURL) {
		return streamURL, nil
	}
	if looksPlayable && isNonContentMediaPath(streamURL) {
		return "", fmt.Errorf("external usenet engine selected non-content media path: %s", path.Base(streamURL))
	}

	selected, err := s.findExternalWebDAVMediaFileForHints(ctx, engine, streamURL, hints)
	if err != nil {
		return "", err
	}
	if selected == "" {
		return "", fmt.Errorf("external usenet WebDAV directory contains no playable media files")
	}
	return selected, nil
}

// findExistingExternalUsenetResolution looks for the release already present on
// the engine's WebDAV. It returns an error only when the release exists but has
// no file for the requested episode, so callers fail instead of resubmitting.
func (s *Service) findExistingExternalUsenetResolution(ctx context.Context, engine config.UsenetEngineSettings, candidate models.NZBResult, sourceNZBPath string, hints mediaresolve.SelectionHints) (string, bool, error) {
	if strings.TrimSpace(engine.WebDAVBaseURL) == "" {
		log.Printf("[playback] external usenet existing resolution check skipped engine=%q type=%q fileName=%q reason=%q", engine.Name, engine.Type, sourceNZBPath, "webdavBaseUrl not configured")
		return "", false, nil
	}
	streamURL, ok, err := s.resolveExternalWebDAVFallback(ctx, engine, strings.TrimSpace(candidate.Title), sourceNZBPath, hints)
	if err != nil {
		if errors.Is(err, ErrEpisodeNotInRelease) {
			return "", false, err
		}
		log.Printf("[playback] external usenet existing resolution check failed engine=%q type=%q fileName=%q: %v", engine.Name, engine.Type, sourceNZBPath, err)
		return "", false, nil
	}
	if !ok || strings.TrimSpace(streamURL) == "" {
		log.Printf("[playback] external usenet existing resolution check miss engine=%q type=%q fileName=%q title=%q", engine.Name, engine.Type, sourceNZBPath, strings.TrimSpace(candidate.Title))
		return "", false, nil
	}
	return streamURL, true, nil
}

func (s *Service) resolveExternalWebDAVFallback(ctx context.Context, engine config.UsenetEngineSettings, submittedTitle, sourceNZBPath string, hints mediaresolve.SelectionHints) (string, bool, error) {
	engineType := strings.ToLower(strings.TrimSpace(engine.Type))
	releaseNames := externalFallbackReleaseNames(submittedTitle, sourceNZBPath)
	if len(releaseNames) == 0 {
		return "", false, nil
	}
	basePaths := externalFallbackBasePaths(engine)
	if len(basePaths) == 0 {
		return "", false, nil
	}

	for _, releaseName := range releaseNames {
		for _, basePath := range basePaths {
			for _, candidatePath := range externalExactFallbackPaths(engineType, basePath, releaseName) {
				candidateURL, err := externalWebDAVURL(engine, candidatePath)
				if err != nil {
					return "", true, err
				}
				if isExternalPlayableURL(candidateURL) {
					if ok := s.externalWebDAVURLExists(ctx, engine, candidateURL); ok {
						return candidateURL, true, nil
					}
				}
				selected, err := s.findExternalWebDAVMediaFileForHints(ctx, engine, candidateURL, hints)
				if err != nil {
					if errors.Is(err, ErrEpisodeNotInRelease) {
						return "", true, err
					}
					continue
				}
				if selected == "" {
					continue
				}
				return selected, true, nil
			}
		}
	}

	return "", false, nil
}

func externalFallbackReleaseNames(submittedTitle, sourceNZBPath string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, 4)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if strings.EqualFold(path.Ext(value), ".nzb") {
			value = strings.TrimSuffix(value, path.Ext(value))
		}
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		out = append(out, value)
	}
	add(sourceNZBPath)
	if base := stripDuplicateReleaseSuffix(sourceNZBPath); base != sourceNZBPath {
		add(base)
	}
	add(submittedTitle)
	// Indexer titles sometimes carry the media extension ("Release.mkv"), while
	// externalReleaseName strips it from engine-reported names. Include the bare
	// release name so both sides normalize the same way.
	for _, name := range append([]string(nil), out...) {
		add(externalReleaseName(name))
	}
	return out
}

func externalExactFallbackPaths(engineType, basePath, releaseName string) []string {
	switch strings.ToLower(strings.TrimSpace(engineType)) {
	case "altmount":
		out := []string{path.Join(basePath, releaseName)}
		for ext := range playableExtensionPriority {
			out = append(out, path.Join(basePath, releaseName+ext))
		}
		return out
	default:
		return []string{path.Join(basePath, releaseName)}
	}
}

func stripDuplicateReleaseSuffix(value string) string {
	value = strings.TrimSpace(value)
	ext := path.Ext(value)
	if strings.EqualFold(ext, ".nzb") {
		value = strings.TrimSuffix(value, ext)
	}
	idx := strings.LastIndex(value, "_")
	if idx <= 0 || idx == len(value)-1 {
		return value
	}
	if _, err := strconv.Atoi(value[idx+1:]); err != nil {
		return value
	}
	return value[:idx]
}

func externalFallbackBasePaths(engine config.UsenetEngineSettings) []string {
	engineType := strings.ToLower(strings.TrimSpace(engine.Type))
	switch engineType {
	case "altmount":
		category := strings.TrimSpace(engine.Category)
		if category == "" {
			category = strings.TrimSpace(engine.Config["webdavCategory"])
		}
		if category == "" {
			category = "Default"
		}
		completeDir := strings.Trim(strings.TrimSpace(engine.Config["webdavCompleteDir"]), "/")
		if completeDir == "" {
			completeDir = "complete"
		}
		return []string{"", category, path.Join(category, completeDir), path.Join(completeDir, category)}
	case "decypharr":
		return []string{"", "nzbs"}
	case "nzbdav", "nzbdavex":
		category := strings.TrimSpace(engine.Category)
		if category == "" {
			category = strings.TrimSpace(engine.Config["webdavCategory"])
		}
		out := make([]string, 0, 8)
		if category != "" {
			out = append(out,
				path.Join("completed-symlinks", category),
				path.Join("completed-downloads", category),
				path.Join("content", category),
			)
		} else {
			out = append(out,
				path.Join("completed-symlinks", "uncategorized"),
				path.Join("completed-downloads", "uncategorized"),
				path.Join("content", "uncategorized"),
			)
		}
		out = append(out, "completed-symlinks", "completed-downloads", "content", "")
		if category != "" {
			out = append(out, category)
		}
		return out
	default:
		category := strings.TrimSpace(engine.Category)
		if category == "" {
			category = strings.TrimSpace(engine.Config["webdavCategory"])
		}
		out := []string{""}
		if category != "" {
			out = append(out, category)
		}
		return out
	}
}

func externalWebDAVURL(engine config.UsenetEngineSettings, outputPath string) (string, error) {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" {
		return "", fmt.Errorf("external usenet engine completed without a stream path")
	}
	if strings.HasPrefix(outputPath, "http://") || strings.HasPrefix(outputPath, "https://") {
		return externalWebDAVAbsoluteURL(engine, outputPath)
	}
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" {
		return "", fmt.Errorf("external usenet engine completed at %q but webdavBaseUrl is not configured", outputPath)
	}
	relative := externalWebDAVRelativePath(engine, outputPath)
	if relative == "" {
		return "", fmt.Errorf("unable to map external usenet output path %q to WebDAV URL", outputPath)
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse webdavBaseUrl: %w", err)
	}
	basePath := strings.TrimRight(baseURL.Path, "/")
	relPath := strings.TrimLeft(relative, "/")
	baseURL.Path = joinURLPath(basePath, relPath)
	baseURL.RawQuery = ""
	baseURL.Fragment = ""
	return baseURL.String(), nil
}

func externalWebDAVAbsoluteURL(engine config.UsenetEngineSettings, outputURL string) (string, error) {
	parsed, err := url.Parse(outputURL)
	if err != nil {
		return "", fmt.Errorf("parse external usenet output URL: %w", err)
	}
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" || !isLikelyInternalExternalEngineHost(parsed) {
		return outputURL, nil
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("parse webdavBaseUrl: %w", err)
	}
	basePath := strings.TrimRight(baseURL.Path, "/")
	relPath := strings.TrimLeft(parsed.EscapedPath(), "/")
	if unescaped, unescapeErr := url.PathUnescape(relPath); unescapeErr == nil {
		relPath = unescaped
	}
	baseURL.Path = joinURLPath(basePath, relPath)
	baseURL.RawQuery = parsed.RawQuery
	baseURL.Fragment = ""
	return baseURL.String(), nil
}

func isLikelyInternalExternalEngineHost(parsed *url.URL) bool {
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	port := strings.TrimSpace(parsed.Port())
	if host == "localhost" || host == "127.0.0.1" || host == "0.0.0.0" || host == "::1" {
		return port == "" || port == "8080" || port == "3000"
	}
	return false
}

func isExternalPlayableURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	_, ok := playableExtensionPriority[externalMediaExt(parsed.Path)]
	return ok
}

// externalMediaExt returns the lowercased extension of an engine file name,
// ignoring the closing brackets of obfuscated names such as
// "[PRiVATE]-[WtFnZb]-[Show.S02E01.1080p.WEB-DL-NTb.mkv]".
func externalMediaExt(name string) string {
	return strings.ToLower(path.Ext(strings.TrimRight(strings.TrimSpace(name), "])")))
}

func (s *Service) findExternalWebDAVMediaFile(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string, depth int) (string, error) {
	if depth > webDAVScanMaxDepth {
		return "", nil
	}
	entries, err := s.listExternalWebDAVDirectory(ctx, engine, directoryURL)
	if err != nil {
		return "", err
	}

	var bestURL string
	var bestSize int64 = -1
	var bestPriority int = 999

	for _, entry := range entries {
		if entry.URL == "" {
			continue
		}
		if entry.IsDir {
			name := strings.ToLower(strings.Trim(strings.TrimSpace(entry.Name), "/"))
			if name == "sample" || name == "samples" || name == "extras" || name == "extra" {
				continue
			}
			nested, nestedErr := s.findExternalWebDAVMediaFile(ctx, engine, entry.URL, depth+1)
			if nestedErr != nil {
				return "", nestedErr
			}
			if nested == "" {
				continue
			}
			nestedSize := entry.Size
			nestedPriority := externalMediaPriority(nested)
			if shouldPreferExternalMedia(nestedPriority, nestedSize, bestPriority, bestSize) {
				bestURL = nested
				bestSize = nestedSize
				bestPriority = nestedPriority
			}
			continue
		}

		if isExternalRcloneLinkURL(entry.URL) {
			if !isExternalPlayableRcloneLink(entry.URL, entry.Name) || isNonContentMediaPath(entry.URL) {
				continue
			}
			resolved, linkErr := s.resolveExternalRcloneLink(ctx, engine, entry.URL)
			if linkErr != nil {
				return "", linkErr
			}
			if resolved == "" {
				continue
			}
			priority := externalMediaPriorityForPath(firstNonEmpty(entry.Name, entry.URL))
			if shouldPreferExternalMedia(priority, entry.Size, bestPriority, bestSize) {
				bestURL = resolved
				bestSize = entry.Size
				bestPriority = priority
			}
			continue
		}

		if !isExternalPlayableURL(entry.URL) || isNonContentMediaPath(entry.URL) {
			continue
		}
		priority := externalMediaPriority(entry.URL)
		if shouldPreferExternalMedia(priority, entry.Size, bestPriority, bestSize) {
			bestURL = entry.URL
			bestSize = entry.Size
			bestPriority = priority
		}
	}

	return bestURL, nil
}

// externalMediaEntry is a playable file found while walking an external
// engine's WebDAV release directory. Rclone links are resolved lazily so only
// the selected file costs a round-trip.
type externalMediaEntry struct {
	url        string
	label      string
	priority   int
	rcloneLink bool
}

// findExternalWebDAVMediaFileForHints selects the media file for the hinted
// episode inside a release directory. Without an explicit episode target it
// keeps the largest/highest-priority selection of findExternalWebDAVMediaFile.
// A directory with playable files but none for the target episode returns
// ErrEpisodeNotInRelease.
func (s *Service) findExternalWebDAVMediaFileForHints(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string, hints mediaresolve.SelectionHints) (string, error) {
	if !hasExplicitEpisodeTarget(hints) {
		return s.findExternalWebDAVMediaFile(ctx, engine, directoryURL, 0)
	}
	entries, err := s.collectExternalWebDAVMediaEntries(ctx, engine, directoryURL, 0)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", nil
	}
	candidates := make([]mediaresolve.Candidate, len(entries))
	for i, entry := range entries {
		candidates[i] = mediaresolve.Candidate{Label: entry.label, Priority: entry.priority}
	}
	if strings.TrimSpace(hints.Directory) == "" {
		hints.Directory = externalURLPathLabel(directoryURL)
	}
	idx, reason := mediaresolve.SelectBestCandidate(candidates, hints)
	if idx < 0 {
		if strings.TrimSpace(reason) == "" {
			reason = "no file matches the requested episode"
		}
		return "", fmt.Errorf("%w: %s", ErrEpisodeNotInRelease, reason)
	}
	selected := entries[idx]
	log.Printf("[playback] external usenet selected episode file %q (%s)", selected.label, reason)
	if selected.rcloneLink {
		return s.resolveExternalRcloneLink(ctx, engine, selected.url)
	}
	return selected.url, nil
}

func (s *Service) collectExternalWebDAVMediaEntries(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string, depth int) ([]externalMediaEntry, error) {
	if depth > webDAVScanMaxDepth {
		return nil, nil
	}
	entries, err := s.listExternalWebDAVDirectory(ctx, engine, directoryURL)
	if err != nil {
		return nil, err
	}
	var out []externalMediaEntry
	for _, entry := range entries {
		if entry.URL == "" {
			continue
		}
		if entry.IsDir {
			name := strings.ToLower(strings.Trim(strings.TrimSpace(entry.Name), "/"))
			if name == "sample" || name == "samples" || name == "extras" || name == "extra" {
				continue
			}
			nested, nestedErr := s.collectExternalWebDAVMediaEntries(ctx, engine, entry.URL, depth+1)
			if nestedErr != nil {
				return nil, nestedErr
			}
			out = append(out, nested...)
			continue
		}
		if isExternalRcloneLinkURL(entry.URL) {
			if !isExternalPlayableRcloneLink(entry.URL, entry.Name) || isNonContentMediaPath(entry.URL) {
				continue
			}
			label := externalURLPathLabel(entry.URL)
			out = append(out, externalMediaEntry{
				url:        entry.URL,
				label:      strings.TrimSuffix(label, path.Ext(label)),
				priority:   externalMediaPriorityForPath(firstNonEmpty(entry.Name, entry.URL)),
				rcloneLink: true,
			})
			continue
		}
		if !isExternalPlayableURL(entry.URL) || isNonContentMediaPath(entry.URL) {
			continue
		}
		out = append(out, externalMediaEntry{
			url:      entry.URL,
			label:    externalURLPathLabel(entry.URL),
			priority: externalMediaPriority(entry.URL),
		})
	}
	return out, nil
}

// externalURLPathLabel returns the decoded path of a WebDAV URL for episode
// matching (release directory and file names carry the SxxEyy codes).
func externalURLPathLabel(rawURL string) string {
	pathText := strings.TrimSpace(rawURL)
	if parsed, err := url.Parse(pathText); err == nil && parsed.Path != "" {
		pathText = parsed.Path
	}
	if decoded, err := url.PathUnescape(pathText); err == nil {
		pathText = decoded
	}
	return pathText
}

// externalResolutionConflictsWithTargetEpisode reports whether a completed
// external resolution points at a file for a different episode than the one
// the candidate targets (a reused season-pack resolution).
func externalResolutionConflictsWithTargetEpisode(webDAVPath string, candidate models.NZBResult) bool {
	if strings.TrimSpace(webDAVPath) == "" {
		return false
	}
	return resolvedFileConflictsWithTargetEpisode(externalURLPathLabel(webDAVPath), candidate)
}

func (s *Service) resolveExternalRcloneLink(ctx context.Context, engine config.UsenetEngineSettings, linkURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, linkURL, nil)
	if err != nil {
		return "", fmt.Errorf("build external WebDAV rclonelink request: %w", err)
	}
	applyExternalWebDAVAuth(req, engine)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("read external WebDAV rclonelink: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("external WebDAV rclonelink returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", fmt.Errorf("read external WebDAV rclonelink body: %w", err)
	}
	target := strings.Trim(strings.TrimSpace(string(body)), "\x00")
	if target == "" {
		return "", nil
	}
	resolved, err := externalWebDAVURL(engine, target)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

func (s *Service) externalWebDAVURLExists(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, rawURL, nil)
	if err != nil {
		return false
	}
	applyExternalWebDAVAuth(req, engine)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return true
	}
	if resp.StatusCode != http.StatusMethodNotAllowed {
		return false
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Range", "bytes=0-0")
	applyExternalWebDAVAuth(req, engine)
	resp, err = s.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

func isExternalRcloneLinkURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.EqualFold(path.Ext(parsed.Path), ".rclonelink")
}

func isExternalPlayableRcloneLink(rawURL string, name string) bool {
	if isExternalPlayableRcloneLinkName(name) {
		return true
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return isExternalPlayableRcloneLinkName(path.Base(parsed.Path))
}

func isExternalPlayableRcloneLinkName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	lower := strings.ToLower(name)
	if !strings.HasSuffix(lower, ".rclonelink") {
		return false
	}
	mediaName := strings.TrimSuffix(name, name[len(name)-len(".rclonelink"):])
	ext := strings.ToLower(path.Ext(mediaName))
	_, ok := playableExtensionPriority[ext]
	return ok
}

// isExternalWebDAVCollection reports whether rawURL is a WebDAV directory.
// Any error is treated as "not a directory" so callers keep their old path.
func (s *Service) isExternalWebDAVCollection(ctx context.Context, engine config.UsenetEngineSettings, rawURL string) bool {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", strings.TrimRight(rawURL, "/"), strings.NewReader(`<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/></D:prop></D:propfind>`))
	if err != nil {
		return false
	}
	req.Header.Set("Depth", "0")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	applyExternalWebDAVAuth(req, engine)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	var multi webDAVMultiStatus
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&multi); err != nil {
		return false
	}
	for _, response := range multi.Responses {
		if response.firstOKProp().ResourceType.Collection != nil {
			return true
		}
	}
	return false
}

func (s *Service) listExternalWebDAVDirectory(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string) ([]webDAVEntry, error) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", ensureTrailingSlash(directoryURL), strings.NewReader(`<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:getcontentlength/><D:resourcetype/></D:prop></D:propfind>`))
	if err != nil {
		return nil, fmt.Errorf("build WebDAV PROPFIND: %w", err)
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	applyExternalWebDAVAuth(req, engine)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list external WebDAV directory: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("external WebDAV PROPFIND returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var multi webDAVMultiStatus
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&multi); err != nil {
		return nil, fmt.Errorf("parse external WebDAV PROPFIND: %w", err)
	}

	baseURL, err := url.Parse(ensureTrailingSlash(directoryURL))
	if err != nil {
		return nil, fmt.Errorf("parse WebDAV directory URL: %w", err)
	}

	entries := make([]webDAVEntry, 0, len(multi.Responses))
	for _, response := range multi.Responses {
		entryURL := resolveWebDAVHref(baseURL, response.Href)
		if entryURL == "" || sameURLPath(entryURL, baseURL.String()) {
			continue
		}
		prop := response.firstOKProp()
		name := strings.TrimSpace(prop.DisplayName)
		if name == "" {
			if parsed, parseErr := url.Parse(entryURL); parseErr == nil {
				name = path.Base(strings.TrimRight(parsed.Path, "/"))
			}
		}
		entries = append(entries, webDAVEntry{
			Name:  name,
			URL:   entryURL,
			Size:  parseInt64String(prop.ContentLength),
			IsDir: prop.ResourceType.Collection != nil || strings.HasSuffix(entryURL, "/"),
		})
	}
	return entries, nil
}

type webDAVMultiStatus struct {
	Responses []webDAVResponse `xml:"response"`
}

type webDAVResponse struct {
	Href     string            `xml:"href"`
	PropStat []webDAVPropStats `xml:"propstat"`
}

type webDAVPropStats struct {
	Status string        `xml:"status"`
	Prop   webDAVXMLProp `xml:"prop"`
}

type webDAVXMLProp struct {
	DisplayName   string             `xml:"displayname"`
	ContentLength string             `xml:"getcontentlength"`
	ResourceType  webDAVResourceType `xml:"resourcetype"`
}

type webDAVResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (r webDAVResponse) firstOKProp() webDAVXMLProp {
	for _, propStat := range r.PropStat {
		if strings.Contains(propStat.Status, " 200 ") || strings.HasPrefix(propStat.Status, "HTTP/1.1 200") || strings.TrimSpace(propStat.Status) == "" {
			return propStat.Prop
		}
	}
	if len(r.PropStat) > 0 {
		return r.PropStat[0].Prop
	}
	return webDAVXMLProp{}
}

func resolveWebDAVHref(baseURL *url.URL, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	ref, err := url.Parse(href)
	if err != nil {
		return ""
	}
	if ref.IsAbs() && isLikelyInternalExternalEngineHost(ref) {
		resolved := *ref
		resolved.Scheme = baseURL.Scheme
		resolved.Host = baseURL.Host

		basePath := strings.TrimRight(baseURL.EscapedPath(), "/")
		refPath := resolved.EscapedPath()
		if basePath != "" && !strings.HasPrefix(strings.TrimRight(refPath, "/")+"/", basePath+"/") {
			relPath := strings.TrimLeft(refPath, "/")
			if unescaped, unescapeErr := url.PathUnescape(relPath); unescapeErr == nil {
				relPath = unescaped
			}
			resolved.Path = joinURLPath(basePath, relPath)
			resolved.RawPath = ""
		}
		return resolved.String()
	}
	resolved := baseURL.ResolveReference(ref)
	return resolved.String()
}

func applyExternalWebDAVAuth(req *http.Request, engine config.UsenetEngineSettings) {
	if req == nil {
		return
	}
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
}

func externalWebDAVAuthHeader(engine config.UsenetEngineSettings) string {
	if engine.WebDAVUsername == "" && engine.WebDAVPassword == "" {
		return ""
	}
	token := base64.StdEncoding.EncodeToString([]byte(engine.WebDAVUsername + ":" + engine.WebDAVPassword))
	return "Authorization: Basic " + token + "\r\n"
}

func sameURLPath(a string, b string) bool {
	au, errA := url.Parse(a)
	bu, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
	}
	return au.Scheme == bu.Scheme && au.Host == bu.Host && strings.TrimRight(au.Path, "/") == strings.TrimRight(bu.Path, "/")
}

func ensureTrailingSlash(rawURL string) string {
	if strings.HasSuffix(rawURL, "/") {
		return rawURL
	}
	return rawURL + "/"
}

func externalMediaPriority(rawURL string) int {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return 999
	}
	return externalMediaPriorityForPath(parsed.Path)
}

func externalMediaPriorityForPath(value string) int {
	if strings.HasSuffix(strings.ToLower(value), ".rclonelink") {
		value = value[:len(value)-len(".rclonelink")]
	}
	if priority, ok := playableExtensionPriority[externalMediaExt(value)]; ok {
		return priority
	}
	return 999
}

func shouldPreferExternalMedia(priority int, size int64, bestPriority int, bestSize int64) bool {
	if bestSize < 0 {
		return true
	}
	if size > 0 && bestSize > 0 && size != bestSize {
		return size > bestSize
	}
	return priority < bestPriority
}

func parseInt64String(value string) int64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0
	}
	return parsed
}

func externalWebDAVRelativePath(engine config.UsenetEngineSettings, outputPath string) string {
	outputPath = strings.TrimSpace(outputPath)
	prefix := strings.TrimSpace(engine.Config["webdavPathPrefix"])
	if prefix != "" {
		if rel, ok := trimPathPrefix(outputPath, prefix); ok {
			return rel
		}
	}
	for _, prefix := range []string{"/mnt/davex", "/mnt/nzbdav"} {
		if rel, ok := trimPathPrefix(outputPath, prefix); ok {
			return rel
		}
	}
	for _, marker := range []string{"/webdav/", "/completed-symlinks/", "/completed-downloads/", "/content/", "/__all__/", "/nzbs/"} {
		if idx := strings.Index(outputPath, marker); idx >= 0 {
			if marker == "/webdav/" {
				return outputPath[idx+len(marker):]
			}
			return outputPath[idx+1:]
		}
	}
	return strings.TrimLeft(outputPath, "/")
}

func trimPathPrefix(value, prefix string) (string, bool) {
	value = strings.TrimSpace(value)
	prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return value, true
	}
	if value == prefix {
		return "", true
	}
	if strings.HasPrefix(value, prefix+"/") {
		return strings.TrimLeft(strings.TrimPrefix(value, prefix), "/"), true
	}
	return "", false
}

func joinURLPath(basePath, relPath string) string {
	switch {
	case basePath == "" && relPath == "":
		return "/"
	case basePath == "":
		return "/" + relPath
	case relPath == "":
		return basePath
	default:
		return basePath + "/" + relPath
	}
}

func estimateNZBFileSize(nzbBytes []byte) int64 {
	fileSize := int64(0)
	if parsed, parseErr := nzbparser.Parse(bytes.NewReader(nzbBytes)); parseErr == nil && len(parsed.Files) > 0 {
		for _, f := range parsed.Files {
			var size int64
			for _, seg := range f.Segments {
				size += int64(seg.Bytes)
			}
			if size > fileSize {
				fileSize = size
			}
		}
	}
	return fileSize
}

func firstPositiveInt64(values ...int64) int64 {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (s *Service) indexerUserAgent(indexer string) string {
	if s.cfg == nil {
		return ""
	}
	settings, err := s.cfg.Load()
	if err != nil {
		return ""
	}
	return settings.IndexerUserAgent(indexer)
}

func (s *Service) stealthProxyURL(indexer string) string {
	if s.cfg == nil {
		return ""
	}
	settings, err := s.cfg.Load()
	if err != nil {
		return ""
	}
	return settings.StealthProxyForIndexer(indexer)
}

func externalUsenetEnabledForCandidate(settings config.Settings, candidate models.NZBResult) bool {
	return externalUsenetEnabledForProfile(settings, strings.TrimSpace(candidate.Attributes["profileId"]))
}

func externalUsenetEnabledForProfile(settings config.Settings, profileID string) bool {
	return len(usenetengine.EnabledEngines(settings, profileID)) > 0
}

func (s *Service) fetchNZB(ctx context.Context, downloadURL string, candidate models.NZBResult) ([]byte, string, error) {
	s.nzbFetchCount.Add(1)
	data, header, err := nzbfetch.Shared.FetchVia(ctx, s.httpClient, s.providerBreaker, downloadURL, candidate, s.indexerUserAgent(candidate.Indexer), s.stealthProxyURL(candidate.Indexer))
	if err != nil {
		return nil, "", err
	}
	return data, deriveFileName(&http.Response{Header: header}, downloadURL, candidate), nil
}

func deriveFileName(resp *http.Response, downloadURL string, candidate models.NZBResult) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if name := parseFileNameFromContentDisposition(cd); name != "" {
			return ensureNZBExtension(name)
		}
	}

	if parsed, err := url.Parse(downloadURL); err == nil {
		base := path.Base(parsed.Path)
		if base != "" && base != "/" {
			return ensureNZBExtension(base)
		}
	}

	if strings.TrimSpace(candidate.Title) != "" {
		safe := strings.Map(func(r rune) rune {
			switch {
			case r == ' ':
				return '.'
			case r >= 'a' && r <= 'z':
				fallthrough
			case r >= 'A' && r <= 'Z':
				fallthrough
			case r >= '0' && r <= '9':
				return r
			case r == '.' || r == '-' || r == '_':
				return r
			default:
				return -1
			}
		}, candidate.Title)
		if safe != "" {
			return ensureNZBExtension(safe)
		}
	}

	return ensureNZBExtension("novastream")
}

func parseFileNameFromContentDisposition(header string) string {
	parts := strings.Split(header, ";")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "filename=") {
			value := strings.TrimPrefix(part, "filename=")
			value = strings.Trim(value, "\"'")
			if value != "" {
				return value
			}
		}
	}
	return ""
}

func ensureNZBExtension(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".nzb") {
		return name
	}
	return name + ".nzb"
}

const webDAVScanMaxDepth = 3
const (
	suspiciousSelectedMediaMinAdvertisedSize = 300 * 1024 * 1024
	suspiciousSelectedMediaMaxSize           = 100 * 1024 * 1024
	suspiciousSelectedMediaRatioDivisor      = 4
)

var playableExtensionPriority = map[string]int{
	".mp4":  0,
	".m4v":  1,
	".mkv":  2,
	".webm": 3,
	".mov":  4,
	".avi":  5,
	".mpg":  6,
	".mpeg": 6,
	".ts":   7,
	".m2ts": 7,
	".mts":  7,
}

var episodeSpecificReleasePattern = regexp.MustCompile(`(?i)s\d{1,2}\s*e\d{1,4}`)

type webDAVEntry struct {
	Name  string
	URL   string
	Size  int64
	IsDir bool
}

type mediaFileCandidate struct {
	path     string
	priority int
}

func isNonContentMediaPath(mediaPath string) bool {
	base := strings.ToLower(path.Base(strings.TrimSpace(mediaPath)))
	if base == "" || base == "." || base == "/" {
		return false
	}
	if _, ok := playableExtensionPriority[strings.ToLower(path.Ext(base))]; !ok {
		return false
	}
	return strings.Contains(base, "sample") ||
		strings.Contains(base, "extras") ||
		strings.Contains(base, "trailer") ||
		strings.Contains(base, "featurette") ||
		strings.Contains(base, "bonus") ||
		strings.Contains(base, "promo")
}

func fileSizeFromPtr(size *int64) int64 {
	if size == nil {
		return 0
	}
	return *size
}

func (s *Service) validateResolvedMediaFile(finalPath, storagePath string, candidate models.NZBResult) error {
	if s.metadataSvc == nil {
		return nil
	}
	selectedSize := s.fileSizeForPath(finalPath)
	if selectedSize <= 0 {
		return nil
	}

	expectedSize := expectedPerFileSize(candidate)
	if expectedSize <= 0 {
		return nil
	}

	if selectedSize < suspiciousSelectedMediaMaxSize &&
		expectedSize >= suspiciousSelectedMediaMinAdvertisedSize &&
		selectedSize*suspiciousSelectedMediaRatioDivisor < expectedSize {
		log.Printf("[playback] rejected suspiciously small media selection finalPath=%q storagePath=%q selectedSize=%d expectedSize=%d title=%q",
			finalPath, storagePath, selectedSize, expectedSize, candidate.Title)
		return fmt.Errorf("resolved media file appears to be a short sample: %s (%d MB selected from %d MB release)",
			path.Base(finalPath), selectedSize/(1024*1024), expectedSize/(1024*1024))
	}

	return nil
}

func (s *Service) fileSizeForPath(filePath string) int64 {
	if s.metadataSvc == nil || strings.TrimSpace(filePath) == "" {
		return 0
	}
	meta, err := s.metadataSvc.GetFileMetadata(filePath)
	if err != nil {
		log.Printf("[playback] failed to read metadata for selected media file %q: %v", filePath, err)
		return 0
	}
	if meta == nil {
		return 0
	}
	return meta.GetFileSize()
}

func expectedPerFileSize(candidate models.NZBResult) int64 {
	if candidate.SizeBytes <= 0 {
		return 0
	}
	if candidate.SizePerFile {
		return candidate.SizeBytes
	}
	if candidate.EpisodeCount > 1 {
		return 0
	}
	if isEpisodeSpecificRelease(candidate) {
		return candidate.SizeBytes
	}
	return 0
}

func isEpisodeSpecificRelease(candidate models.NZBResult) bool {
	title := strings.ToLower(strings.TrimSpace(candidate.Title))
	if title == "" {
		return false
	}
	if candidate.Attributes != nil {
		if code := strings.ToLower(strings.TrimSpace(candidate.Attributes["targetEpisodeCode"])); code != "" && strings.Contains(title, strings.ToLower(code)) {
			return true
		}
		if season, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetSeason"])); season > 0 {
			if episode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetEpisode"])); episode > 0 {
				if strings.Contains(title, fmt.Sprintf("s%02de%02d", season, episode)) {
					return true
				}
			}
		}
	}
	return episodeSpecificReleasePattern.MatchString(title)
}

// buildSelectionHintsFromCandidate extracts selection hints from an NZBResult for file matching.
// This enables episode matching (S01E01) when selecting files from multi-file NZBs.
func buildSelectionHintsFromCandidate(candidate models.NZBResult, directory string) mediaresolve.SelectionHints {
	hints := mediaresolve.SelectionHints{
		ReleaseTitle: candidate.Title,
		QueueName:    candidate.GUID,
		Directory:    directory,
	}

	if candidate.Attributes != nil {
		hints.MappedSeason = candidate.Attributes["episodeMappingSource"] != ""
		hints.AlternateEpisodes = mediaresolve.ReadEpisodeAliases(candidate.Attributes["episodeSelectionAliases"])
		if code := strings.TrimSpace(candidate.Attributes["targetEpisodeCode"]); code != "" {
			hints.TargetEpisodeCode = code
		}
		if season, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetSeason"])); season > 0 {
			hints.TargetSeason = season
		}
		if episode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetEpisode"])); episode > 0 {
			hints.TargetEpisode = episode
		}
		if absoluteEpisode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["absoluteEpisodeNumber"])); absoluteEpisode > 0 {
			hints.AbsoluteEpisodeNumber = absoluteEpisode
		} else if absoluteEpisode, _ := strconv.Atoi(strings.TrimSpace(candidate.Attributes["targetAbsoluteEpisode"])); absoluteEpisode > 0 {
			hints.AbsoluteEpisodeNumber = absoluteEpisode
		}
		// Build episode code if we have season/episode but no code
		if hints.TargetEpisodeCode == "" && hints.TargetSeason > 0 && hints.TargetEpisode > 0 {
			hints.TargetEpisodeCode = fmt.Sprintf("S%02dE%02d", hints.TargetSeason, hints.TargetEpisode)
		}
		// Daily show detection
		if isDaily := strings.TrimSpace(candidate.Attributes["isDaily"]); isDaily == "true" {
			hints.IsDaily = true
		}
		// Air date for daily shows
		if airDate := strings.TrimSpace(candidate.Attributes["targetAirDate"]); airDate != "" {
			hints.TargetAirDate = airDate
		}
	}

	return hints
}

// hasExplicitEpisodeTarget reports whether hints name a specific episode, in
// which case file selection must match it rather than fall back to any file.
func hasExplicitEpisodeTarget(hints mediaresolve.SelectionHints) bool {
	return (hints.TargetSeason > 0 && hints.TargetEpisode > 0) ||
		strings.TrimSpace(hints.TargetEpisodeCode) != "" ||
		hints.AbsoluteEpisodeNumber > 0 ||
		(hints.IsDaily && strings.TrimSpace(hints.TargetAirDate) != "")
}

// findBestMediaFile recursively scans a directory for the best playable media file
func (s *Service) findBestMediaFile(dirPath string, hints mediaresolve.SelectionHints) (string, error) {
	var candidates []mediaFileCandidate
	var resolverCandidates []mediaresolve.Candidate
	bestIdx := -1
	// Non-playable names seen, so a "no playable media" failure says what the
	// import actually holds (e.g. unextracted .r00 volumes) in remote logs.
	var skippedSample []string
	skippedTotal := 0

	var scan func(currentPath string, depth int) error
	scan = func(currentPath string, depth int) error {
		if depth > webDAVScanMaxDepth {
			return nil
		}

		// List files in current directory
		files, err := s.metadataSvc.ListDirectory(currentPath)
		if err != nil {
			log.Printf("[playback] failed to list directory %q: %v", currentPath, err)
			return err
		}

		log.Printf("[playback] scanning directory %q: found %d files", currentPath, len(files))

		// Check each file
		for _, filename := range files {
			ext := strings.ToLower(path.Ext(filename))
			priority, isPlayable := playableExtensionPriority[ext]
			if !isPlayable {
				skippedTotal++
				if len(skippedSample) < 20 {
					skippedSample = append(skippedSample, path.Join(currentPath, filename))
				}
			}

			if isPlayable {
				// Skip sample/extras files early - these should never be selected
				lowerName := strings.ToLower(filename)
				if strings.Contains(lowerName, "sample") || strings.Contains(lowerName, "extras") {
					log.Printf("[playback] skipping sample/extras file: %q", filename)
					continue
				}

				filePath := path.Join(currentPath, filename)
				log.Printf("[playback] found playable file: %q (ext=%s priority=%d)", filePath, ext, priority)

				candidates = append(candidates, mediaFileCandidate{
					path:     filePath,
					priority: priority,
				})
				resolverCandidates = append(resolverCandidates, mediaresolve.Candidate{
					Label:    filePath,
					Priority: priority,
				})
				idx := len(candidates) - 1
				if bestIdx == -1 || candidates[idx].priority < candidates[bestIdx].priority {
					bestIdx = idx
				}
			}
		}

		// Scan subdirectories
		subdirs, err := s.metadataSvc.ListSubdirectories(currentPath)
		if err != nil {
			log.Printf("[playback] failed to list subdirectories in %q: %v", currentPath, err)
			return err
		}

		log.Printf("[playback] scanning directory %q: found %d subdirectories", currentPath, len(subdirs))

		for _, subdir := range subdirs {
			// Skip sample/extras directories - they never contain main content
			lowerDir := strings.ToLower(subdir)
			if lowerDir == "sample" || lowerDir == "samples" || lowerDir == "extras" || lowerDir == "extra" {
				log.Printf("[playback] skipping sample/extras directory: %q", subdir)
				continue
			}

			subdirPath := path.Join(currentPath, subdir)
			if err := scan(subdirPath, depth+1); err != nil {
				log.Printf("[playback] error scanning subdirectory %q: %v", subdirPath, err)
			}
		}

		return nil
	}

	if err := scan(dirPath, 0); err != nil {
		return "", err
	}

	if len(candidates) == 0 {
		if skippedTotal > 0 {
			log.Printf("[playback] no playable media under %q; %d non-playable file(s), first %d: %q", dirPath, skippedTotal, len(skippedSample), skippedSample)
		}
		return "", errNoPlayableMediaFiles
	}

	hasExplicitEpisodeTarget := hasExplicitEpisodeTarget(hints)

	if len(candidates) == 1 && !hasExplicitEpisodeTarget {
		log.Printf("[playback] only playable file found; selecting %q", candidates[0].path)
		return candidates[0].path, nil
	}

	selectorHints := hints
	if strings.TrimSpace(selectorHints.Directory) == "" {
		selectorHints.Directory = dirPath
	}

	selectedIdx, reason := mediaresolve.SelectBestCandidate(resolverCandidates, selectorHints)
	if selectedIdx != -1 {
		if strings.TrimSpace(reason) == "" {
			reason = "heuristic match"
		}
		log.Printf("[playback] selected media candidate %q (%s)", candidates[selectedIdx].path, reason)
		return candidates[selectedIdx].path, nil
	}
	if hasExplicitEpisodeTarget {
		if strings.TrimSpace(reason) == "" {
			reason = "no file matches the requested episode"
		}
		return "", fmt.Errorf("%w: %s", ErrEpisodeNotInRelease, reason)
	}

	if bestIdx != -1 {
		log.Printf("[playback] selector did not find a definitive match; falling back to extension priority candidate %q", candidates[bestIdx].path)
		return candidates[bestIdx].path, nil
	}

	log.Printf("[playback] selector returned no result; defaulting to first candidate %q", candidates[0].path)
	return candidates[0].path, nil
}

func (s *Service) isLikelyDirectory(p string) bool {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return false
	}
	if strings.HasSuffix(trimmed, "/") {
		return true
	}
	base := path.Base(trimmed)
	ext := strings.ToLower(path.Ext(base))
	if ext == "" {
		return true
	}
	if _, ok := playableExtensionPriority[ext]; ok {
		return false
	}
	return true
}

type queueMetadata struct {
	SourceNZBPath   string `json:"sourceNzbPath,omitempty"`
	PreflightHealth string `json:"preflightHealth,omitempty"`
}

func (s *Service) persistQueueMetadata(importerSvc *importer.Service, queueID int64, meta queueMetadata) error {
	if importerSvc == nil {
		return fmt.Errorf("importer service unavailable")
	}

	if strings.TrimSpace(meta.SourceNZBPath) == "" && strings.TrimSpace(meta.PreflightHealth) == "" {
		return nil
	}

	encoded, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal queue metadata: %w", err)
	}

	metadataStr := string(encoded)
	if err := importerSvc.Database().Repository.UpdateMetadata(queueID, &metadataStr); err != nil {
		return fmt.Errorf("persist queue metadata: %w", err)
	}

	return nil
}

func parseQueueMetadata(raw *string) queueMetadata {
	if raw == nil {
		return queueMetadata{}
	}

	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return queueMetadata{}
	}

	var meta queueMetadata
	if err := json.Unmarshal([]byte(trimmed), &meta); err != nil {
		log.Printf("[playback] WARN: failed to parse queue metadata %q: %v", trimmed, err)
		return queueMetadata{}
	}

	return meta
}

func queueStatusToHealth(status database.QueueStatus) string {
	switch status {
	case database.QueueStatusPending:
		return "queued"
	case database.QueueStatusProcessing, database.QueueStatusRetrying:
		return "processing"
	case database.QueueStatusCompleted:
		return "healthy"
	case database.QueueStatusFailed:
		return "failed"
	default:
		return strings.TrimSpace(string(status))
	}
}

func (s *Service) buildResolutionFromCompletedItem(queueItem *database.ImportQueueItem, meta queueMetadata) (*models.PlaybackResolution, error) {
	if queueItem == nil {
		return nil, fmt.Errorf("queue item is nil")
	}
	if queueItem.StoragePath == nil || strings.TrimSpace(*queueItem.StoragePath) == "" {
		return nil, fmt.Errorf("completed queue item missing storage path")
	}

	storagePath := strings.TrimSpace(*queueItem.StoragePath)
	finalPath := storagePath
	if s.metadataSvc != nil && s.isLikelyDirectory(storagePath) {
		log.Printf("[playback] storagePath appears to be a directory, scanning for media files: %q", storagePath)
		mediaFile, err := s.findBestMediaFile(storagePath, mediaresolve.SelectionHints{
			ReleaseTitle: meta.SourceNZBPath,
			QueueName:    queueItem.NzbPath,
			Directory:    storagePath,
		})
		if err != nil {
			return nil, fmt.Errorf("directory contains no playable media files: %w", err)
		}

		if mediaFile != "" {
			finalPath = mediaFile
			log.Printf("[playback] found media file in directory: %q", finalPath)
		} else {
			log.Printf("[playback] WARNING: no media file found in directory %q", storagePath)
		}
	}
	if isNonContentMediaPath(finalPath) {
		return nil, fmt.Errorf("resolved media path appears to be a sample/extras file: %s", path.Base(finalPath))
	}
	if err := s.validateResolvedMediaFile(finalPath, storagePath, models.NZBResult{
		Title:     meta.SourceNZBPath,
		SizeBytes: fileSizeFromPtr(queueItem.FileSize),
	}); err != nil {
		return nil, err
	}

	settings, err := s.cfg.Load()
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}

	webdavPath := fmt.Sprintf("%s%s", strings.TrimRight(settings.WebDAV.Prefix, "/"), finalPath)
	fileSize := int64(0)
	if queueItem.FileSize != nil {
		fileSize = *queueItem.FileSize
	}

	health := strings.TrimSpace(meta.PreflightHealth)
	if health == "" {
		health = "healthy"
	}

	resolution := &models.PlaybackResolution{
		QueueID:      queueItem.ID,
		WebDAVPath:   webdavPath,
		HealthStatus: health,
		FileSize:     fileSize,
	}

	if strings.TrimSpace(meta.SourceNZBPath) != "" {
		resolution.SourceNZBPath = strings.TrimSpace(meta.SourceNZBPath)
	}

	return resolution, nil
}
