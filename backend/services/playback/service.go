package playback

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"novastream/config"
	"novastream/internal/dnscache"
	"novastream/internal/importer"
	"novastream/internal/integration"
	"novastream/internal/mediaresolve"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/providerbreaker"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/debrid"
	"novastream/services/demomedia"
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
	var unchecked *importer.ResolvedNZBEntry // a cached import that may lack files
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
			unchecked = entry
			log.Printf("[playback] resolved NZB cache miss before fetch downloadURLHash=%q title=%q", downloadURLHash, strings.TrimSpace(candidate.Title))
		}
	} else {
		log.Printf("[playback] resolved NZB cache lookup unavailable downloadURLHash=%q nzbSystemConfigured=false title=%q", downloadURLHash, strings.TrimSpace(candidate.Title))
	}

	nzbBytes, fileName, err := s.fetchNZB(ctx, downloadURL, candidate)
	if err != nil {
		if unchecked != nil && ctx.Err() == nil {
			log.Printf("[playback] NZB not available, playing its older import downloadURLHash=%q storagePath=%q: %v", downloadURLHash, unchecked.StoragePath, err)
			if res, resErr := s.buildInternalPlaybackResolution(cfg, candidate, unchecked.StoragePath, cmp.Or(strings.TrimSpace(unchecked.FileName), strings.TrimSpace(candidate.Title)), unchecked.FileSize, "healthy"); resErr == nil {
				return res, nil
			}
		}
		return nil, err
	}
	return s.resolveNZB(ctx, cfg, candidate, downloadURL, nzbBytes, fileName)
}

// resolveNZB imports an NZB (or hands it to the external usenet engine) and
// returns its streaming path. downloadURL is empty for one no indexer served.
func (s *Service) resolveNZB(ctx context.Context, cfg config.Settings, candidate models.NZBResult, downloadURL string, nzbBytes []byte, fileName string) (*models.PlaybackResolution, error) {
	externalUsenetEnabled := externalUsenetEnabledForCandidate(cfg, candidate)
	downloadURLHash := shortSHA256String(downloadURL)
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

var altMountJobPrefixPattern = regexp.MustCompile(`^\d+-`)

var episodeSpecificReleasePattern = regexp.MustCompile(`(?i)s\d{1,2}\s*e\d{1,4}`)
