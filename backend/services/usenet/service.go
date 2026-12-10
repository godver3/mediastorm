package usenet

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"novastream/config"
	"novastream/internal/nzbfetch"
	"novastream/internal/pool"
	"novastream/internal/requestsecurity"
	"novastream/models"
	"novastream/services/usenetengine"
)

// statClient is one direct NNTP connection used by the health check when
// the pool cannot be (see probeSamples).
type statClient interface {
	ProbeArticle(ctx context.Context, messageID string) (probe articleProbe, present bool, err error)
	Close() error
}

type dialerFunc func(ctx context.Context, settings config.UsenetSettings) (statClient, error)

type Service struct {
	cfg         *config.Manager
	httpClient  *http.Client
	dialer      dialerFunc
	poolManager pool.Manager // Connection pool for faster health checks
	breaker     *nntpCircuitBreaker
	cache       *healthCache
	// probeSem limits health probes running at once across all checks, so
	// checks never take over the connections streams need (see probeWeight).
	probeSem *semaphore.Weighted
}

const (
	defaultRequestTimeout = 60 * time.Second
	// probesPerCheck articles of one check are fetched at once.
	probesPerCheck = 4
	// maxConcurrentProbes caps health probes across all checks.
	maxConcurrentProbes = 16
	// probeSemSize is the weight of probeSem; a probe takes probeWeight of
	// it. Divisible by every limit from 1 to 16.
	probeSemSize = 720720
	// healthProbeTimeout bounds the probes of one check from its first probe
	// on; healthCheckMaxTime bounds the whole check, waiting for probe slots
	// included. A check that runs out of time is undecided.
	healthProbeTimeout = 20 * time.Second
	healthCheckMaxTime = 60 * time.Second
)

func NewService(cfg *config.Manager, poolManager pool.Manager) *Service {
	return &Service{
		cfg:         cfg,
		httpClient:  &http.Client{Timeout: defaultRequestTimeout},
		dialer:      newNNTPClient,
		poolManager: poolManager,
		breaker:     newNNTPCircuitBreaker(),
		cache:       newHealthCache(),
		probeSem:    semaphore.NewWeighted(probeSemSize),
	}
}

func (s *Service) CheckHealth(ctx context.Context, candidate models.NZBResult) (*models.NZBHealthCheck, error) {
	downloadURL := strings.TrimSpace(candidate.DownloadURL)
	if downloadURL == "" {
		downloadURL = strings.TrimSpace(candidate.Link)
	}
	if downloadURL == "" {
		return nil, fmt.Errorf("nzb result is missing a download URL")
	}

	start := time.Now()
	log.Printf("[usenet] health check start title=%q url=%q", strings.TrimSpace(candidate.Title), requestsecurity.URLForLog(downloadURL))

	profileID := strings.TrimSpace(candidate.Attributes["profileId"])
	settings, err := s.loadUsenetSettings()
	if err != nil {
		return nil, err
	}
	enabledAll := len(filterEnabledUsenetProviders(settings.Usenet))
	settings = config.FilterSettingsForProfile(settings, profileID)
	poolMatches := len(filterEnabledUsenetProviders(settings.Usenet)) == enabledAll
	if result, handled, err := s.directUsenetHealthPreflight(settings, profileID, candidate, ""); handled {
		return result, err
	}

	nzbBytes, fileName, err := s.fetchNZB(ctx, downloadURL, candidate)
	if err != nil {
		return nil, err
	}
	return s.evaluateNZBHealth(ctx, settings, poolMatches, candidate, nzbBytes, fileName, start)
}

// CheckHealthWithNZB performs a Usenet health check using a pre-fetched NZB payload.
func (s *Service) CheckHealthWithNZB(ctx context.Context, candidate models.NZBResult, nzbBytes []byte, fileName string) (*models.NZBHealthCheck, error) {
	downloadURL := strings.TrimSpace(candidate.DownloadURL)
	if downloadURL == "" {
		downloadURL = strings.TrimSpace(candidate.Link)
	}
	start := time.Now()
	log.Printf("[usenet] health check start title=%q url=%q (prefetched=true)", strings.TrimSpace(candidate.Title), requestsecurity.URLForLog(downloadURL))

	profileID := strings.TrimSpace(candidate.Attributes["profileId"])
	settings, err := s.loadUsenetSettings()
	if err != nil {
		return nil, err
	}
	enabledAll := len(filterEnabledUsenetProviders(settings.Usenet))
	settings = config.FilterSettingsForProfile(settings, profileID)
	poolMatches := len(filterEnabledUsenetProviders(settings.Usenet)) == enabledAll
	if result, handled, err := s.directUsenetHealthPreflight(settings, profileID, candidate, fileName); handled {
		return result, err
	}

	if len(nzbBytes) == 0 {
		return nil, fmt.Errorf("nzb payload is empty")
	}
	return s.evaluateNZBHealth(ctx, settings, poolMatches, candidate, nzbBytes, fileName, start)
}

func (s *Service) evaluateNZBHealth(ctx context.Context, settings config.Settings, poolMatches bool, candidate models.NZBResult, nzbBytes []byte, fileName string, start time.Time) (*models.NZBHealthCheck, error) {
	nzbMeta, err := extractNZBMetadata(nzbBytes)
	if err != nil {
		return nil, err
	}
	totalSegments := len(nzbMeta.SegmentIDs)
	if totalSegments == 0 {
		return nil, fmt.Errorf("nzb did not contain any segments")
	}

	trimmedName := strings.TrimSpace(fileName)
	enabledProviders := filterEnabledUsenetProviders(settings.Usenet)
	if len(enabledProviders) == 0 {
		return nil, fmt.Errorf("no enabled usenet providers configured")
	}
	viaPool := s.poolProber(poolMatches) != nil

	key := healthCacheKey(nzbBytes, enabledProviders, viaPool)
	if cached, ok := s.cache.get(key); ok {
		result := cloneHealth(cached)
		result.Cached = true
		result.FileName = trimmedName
		logHealthCheckResult(candidate, result, time.Since(start))
		return result, nil
	}

	weight := probeWeight(enabledProviders)
	v, err := s.cache.do(ctx, key, healthCheckMaxTime, func(ctx context.Context) (models.NZBHealthCheck, error) {
		if len(nzbMeta.FileSubjects) > 0 {
			log.Printf("[usenet] files title=%q count=%d list=%s", strings.TrimSpace(candidate.Title), len(nzbMeta.FileSubjects), summarizeNZBFileList(nzbMeta.FileSubjects))
		}
		plan := planHealthSamples(nzbMeta, nzbBytes)
		verdict, err := s.probeSamples(ctx, plan, enabledProviders, poolMatches, weight)
		if err != nil {
			return models.NZBHealthCheck{}, err
		}
		for _, r := range verdict.reasons {
			log.Printf("[usenet] health check title=%q: corrupt article %s", strings.TrimSpace(candidate.Title), r)
		}
		for _, w := range verdict.warnings {
			log.Printf("[usenet] health check title=%q: %s", strings.TrimSpace(candidate.Title), w)
		}
		status := "healthy"
		switch {
		case len(verdict.missing) > 0:
			status = "missing_segments"
		case len(verdict.corrupt) > 0:
			status = "corrupt_segments"
		}
		return models.NZBHealthCheck{
			Status:          status,
			Healthy:         verdict.healthy(),
			CheckedSegments: verdict.checked,
			TotalSegments:   totalSegments,
			MissingSegments: verdict.missing,
			CorruptSegments: verdict.corrupt,
			Warnings:        verdict.warnings,
			Sampled:         totalSegments > verdict.checked,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	result := cloneHealth(v)
	result.FileName = trimmedName
	logHealthCheckResult(candidate, result, time.Since(start))
	return result, nil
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
	return s.cfg.StealthProxyForIndexer(indexer)
}

func (s *Service) loadUsenetSettings() (config.Settings, error) {
	settings, err := s.cfg.Load()
	if err != nil {
		return config.Settings{}, fmt.Errorf("load settings: %w", err)
	}

	return settings, nil
}

func (s *Service) directUsenetHealthPreflight(settings config.Settings, profileID string, candidate models.NZBResult, fileName string) (*models.NZBHealthCheck, bool, error) {
	if len(filterEnabledUsenetProviders(settings.Usenet)) > 0 {
		return nil, false, nil
	}
	if len(usenetengine.EnabledEngines(settings, profileID)) > 0 {
		result, err := externalEngineHealthCheck(candidate, fileName)
		return result, true, err
	}
	return nil, true, fmt.Errorf("no enabled usenet providers configured")
}

func externalEngineHealthCheck(candidate models.NZBResult, fileName string) (*models.NZBHealthCheck, error) {
	result := &models.NZBHealthCheck{
		Status:          "external_engine",
		Healthy:         true,
		CheckedSegments: 0,
		TotalSegments:   0,
		FileName:        strings.TrimSpace(fileName),
	}
	logHealthCheckResult(candidate, result, 0)
	return result, nil
}

func (s *Service) fetchNZB(ctx context.Context, downloadURL string, candidate models.NZBResult) ([]byte, string, error) {
	data, header, err := nzbfetch.Shared.FetchVia(ctx, s.httpClient, nil, downloadURL, candidate, s.indexerUserAgent(candidate.Indexer), s.stealthProxyURL(candidate.Indexer))
	if err != nil {
		return nil, "", err
	}
	return data, deriveNZBFileName(&http.Response{Header: header}, downloadURL, candidate.Title), nil
}

type nzbDocument struct {
	Files []nzbFile `xml:"file"`
}

type nzbFile struct {
	Subject  string       `xml:"subject,attr"`
	Segments []nzbSegment `xml:"segments>segment"`
}

type nzbSegment struct {
	ID     string `xml:",chardata"`
	Number int    `xml:"number,attr"`
}

type nzbMetadata struct {
	Files        []nzbFileSegments
	SegmentIDs   []string
	FileSubjects []string
	HasSevenZip  bool
}

type nzbFileSegments struct {
	Subject  string
	Segments []string
	// Numbers are the NZB segment numbers, parallel to Segments (0 when the
	// NZB gave none). Segments are sorted by them when all are present.
	Numbers []int
	// NumberedFromOne is true when Numbers are exactly 1..len(Segments).
	NumberedFromOne bool
}

func extractNZBMetadata(data []byte) (nzbMetadata, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = false

	var doc nzbDocument
	if err := dec.Decode(&doc); err != nil {
		return nzbMetadata{}, fmt.Errorf("parse nzb: %w", err)
	}

	ids := make([]string, 0)
	hasSevenZip := false
	subjects := make([]string, 0, len(doc.Files))
	files := make([]nzbFileSegments, 0, len(doc.Files))

	for _, file := range doc.Files {
		trimmedSubject := strings.TrimSpace(file.Subject)
		if trimmedSubject != "" {
			subjects = append(subjects, trimmedSubject)
		}
		if containsSevenZipIndicator(trimmedSubject) {
			hasSevenZip = true
		}
		fileSegments := nzbFileSegments{Subject: trimmedSubject}
		for _, segment := range file.Segments {
			id := strings.TrimSpace(segment.ID)
			if id == "" {
				continue
			}
			ids = append(ids, id)
			fileSegments.Segments = append(fileSegments.Segments, id)
			fileSegments.Numbers = append(fileSegments.Numbers, segment.Number)
		}
		sortByNumber(&fileSegments)
		if len(fileSegments.Segments) > 0 {
			files = append(files, fileSegments)
		}
	}

	return nzbMetadata{
		Files:        files,
		SegmentIDs:   ids,
		FileSubjects: subjects,
		HasSevenZip:  hasSevenZip,
	}, nil
}

func extractSegmentIDs(data []byte) ([]string, int, bool, []string, error) {
	meta, err := extractNZBMetadata(data)
	if err != nil {
		return nil, 0, false, nil, err
	}
	return meta.SegmentIDs, len(meta.SegmentIDs), meta.HasSevenZip, meta.FileSubjects, nil
}

func containsSevenZipIndicator(subject string) bool {
	if subject == "" {
		return false
	}
	lower := strings.ToLower(subject)
	if strings.Contains(lower, ".7z") {
		return true
	}
	return strings.Contains(lower, ".7zip")
}

func summarizeNZBFileList(subjects []string) string {
	unique := make([]string, 0, len(subjects))
	seen := make(map[string]struct{}, len(subjects))
	for _, subject := range subjects {
		trimmed := strings.TrimSpace(subject)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		unique = append(unique, trimmed)
	}

	sort.Strings(unique)
	if len(unique) == 0 {
		return ""
	}

	const maxEntries = 10
	if len(unique) <= maxEntries {
		return strings.Join(unique, ", ")
	}

	summary := append([]string{}, unique[:maxEntries]...)
	summary = append(summary, fmt.Sprintf("... (+%d more)", len(unique)-maxEntries))
	return strings.Join(summary, ", ")
}

func logHealthCheckResult(candidate models.NZBResult, result *models.NZBHealthCheck, elapsed time.Duration) {
	log.Printf(
		"[usenet] health result title=%q status=%s sampled=%t checked=%d total=%d missing=%d corrupt=%d cached=%t duration=%s file=%q",
		strings.TrimSpace(candidate.Title),
		result.Status,
		result.Sampled,
		result.CheckedSegments,
		result.TotalSegments,
		len(result.MissingSegments),
		len(result.CorruptSegments),
		result.Cached,
		elapsed,
		strings.TrimSpace(result.FileName),
	)
}

func extractSubjectFileName(subject string) string {
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" {
		return ""
	}
	if start := strings.Index(trimmed, `"`); start >= 0 {
		if end := strings.Index(trimmed[start+1:], `"`); end >= 0 {
			return strings.TrimSpace(trimmed[start+1 : start+1+end])
		}
	}

	fields := strings.Fields(trimmed)
	for i := len(fields) - 1; i >= 0; i-- {
		candidate := strings.Trim(fields[i], `"'()[]`)
		lower := strings.ToLower(candidate)
		if strings.Contains(lower, ".") && lower != "yenc" {
			return candidate
		}
	}
	return ""
}

func isSplitArchiveName(name string) bool {
	if len(name) < 4 {
		return false
	}
	if len(name) >= 4 {
		suffix := name[len(name)-4:]
		if suffix[0] == '.' && suffix[1] == 'r' && suffix[2] >= '0' && suffix[2] <= '9' && suffix[3] >= '0' && suffix[3] <= '9' {
			return true
		}
	}
	if strings.Contains(name, ".part") && strings.HasSuffix(name, ".rar") {
		return true
	}
	// Numbered volumes: name.7z.001, name.001
	return numberedVolumeRE.MatchString(name)
}

func (s *Service) checkSegmentsWithDialer(ctx context.Context, segments []string, providers []config.UsenetSettings) (missing []string, found map[string]articleProbe, err error) {
	return s.checkSegmentsWithDialerLimit(ctx, segments, providers, 0)
}

// checkSegmentsWithDialerLimit is checkSegmentsWithDialer with at most limit
// connections per provider (0: as many as the provider allows).
func (s *Service) checkSegmentsWithDialerLimit(ctx context.Context, segments []string, providers []config.UsenetSettings, limit int) (missing []string, found map[string]articleProbe, err error) {
	remaining := uniqueStrings(segments)
	if len(remaining) == 0 {
		return nil, nil, nil
	}
	found = map[string]articleProbe{}
	// Backups are asked last, as the pool does.
	providers = primariesFirst(providers)

	// Carry only missing segments forward to the next provider. This keeps the
	// "present on any provider" semantics while avoiding a fresh NNTP login per
	// sampled segment. A provider that errors (or is inside an open circuit)
	// is skipped for its cooldown window instead of aborting the whole check,
	// so one bad provider never blocks a healthy secondary.
	checkedAny := false
	var lastErr error
	var minRetry time.Duration
	skippedAny := false
	for _, provider := range providers {
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("usenet health check aborted: %w", err)
		}

		key := nntpProviderKey(provider)
		allowed, probe, retryIn, epoch := s.breaker.allow(key)
		if !allowed {
			skippedAny = true
			if retryIn > 0 && (minRetry == 0 || retryIn < minRetry) {
				minRetry = retryIn
			}
			displayRetry := retryIn
			if displayRetry <= 0 {
				displayRetry = time.Second
			}
			log.Printf("[usenet] provider %q skipped; circuit open, retry in ~%s", nntpProviderLabel(provider), displayRetry.Round(time.Second))
			continue
		}

		missing, got, err := s.checkSegmentsOnProvider(ctx, remaining, provider, limit)
		if err != nil {
			if ctx.Err() != nil {
				// The caller went away (e.g. probe budget); this says nothing
				// about provider health, so no verdict is recorded.
				s.breaker.releaseProbe(key, probe)
			} else {
				s.breaker.recordFailure(key)
			}
			lastErr = err
			log.Printf("[usenet] provider %q failed (%v); falling over to the next provider", nntpProviderLabel(provider), err)
			continue
		}
		s.breaker.recordSuccess(key, epoch)
		checkedAny = true
		for id, p := range got {
			found[id] = p
		}
		remaining = missing
		if len(remaining) == 0 {
			return nil, found, nil
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("usenet health check aborted: %w", err)
	}
	if len(remaining) > 0 {
		if !checkedAny {
			// No provider yielded an answer. Surface the outage as an error so
			// the availability probe stays fail-open.
			if lastErr != nil {
				return nil, nil, fmt.Errorf("all usenet providers failed: %w", lastErr)
			}
			if minRetry <= 0 {
				minRetry = time.Second
			}
			return nil, nil, fmt.Errorf("usenet health check aborted: all providers in cooldown (retry in ~%s)", minRetry.Round(time.Second))
		}
		if skippedAny || lastErr != nil {
			// Some provider answered but another was unavailable (errored or
			// in cooldown). Segments missing from the checked providers are NOT
			// a definitive "missing from all providers" verdict — the release
			// may live on the unavailable provider — so fail open instead.
			reason := "provider(s) in cooldown"
			if lastErr != nil {
				reason = lastErr.Error()
			}
			return nil, nil, fmt.Errorf("usenet health check incomplete: %d segment(s) missing from the checked providers, some providers unavailable (%s)", len(remaining), reason)
		}
	}

	log.Printf("[usenet] %d segment(s) missing from all providers", len(remaining))
	return remaining, found, nil
}

func (s *Service) checkSegmentsOnProvider(ctx context.Context, segments []string, provider config.UsenetSettings, limit int) ([]string, map[string]articleProbe, error) {
	if len(segments) == 0 {
		return nil, nil, nil
	}

	// Bound the whole provider pass (dial + sampled article checks + retries)
	// so a hanging provider fails fast (~12s) and trips the circuit breaker
	// instead of holding the health check hostage until the outer deadline.
	// An earlier outer deadline (e.g. the preflight probe budget) still wins.
	providerTimeout := s.breaker.timeout
	if providerTimeout <= 0 {
		providerTimeout = defaultNNTPProviderTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()

	maxConcurrency := provider.Connections
	if maxConcurrency <= 0 {
		maxConcurrency = 1
	}
	if limit > 0 && maxConcurrency > limit {
		maxConcurrency = limit
	}
	if maxConcurrency > len(segments) {
		maxConcurrency = len(segments)
	}

	segmentCh := make(chan string)
	errCh := make(chan error, 1)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		missing []string
		found   = map[string]articleProbe{}
		errOnce sync.Once
	)

	sendErr := func(err error) {
		errOnce.Do(func() {
			select {
			case errCh <- err:
			default:
			}
		})
	}

	const maxRetries = 2
	const retryDelay = 500 * time.Millisecond

	for i := 0; i < maxConcurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var client statClient
			var err error

			// Helper to get a fresh connection
			getClient := func() error {
				if client != nil {
					client.Close()
				}
				client, err = s.dialer(ctx, provider)
				return err
			}

			// Try initial connection with retries for transient errors (502 auth issues, etc.)
			var connectErr error
			for attempt := 0; attempt <= maxRetries; attempt++ {
				connectErr = getClient()
				if connectErr == nil {
					break
				}

				// Check if this is a retryable error (502, connection issues)
				if !isRetryableNNTPError(connectErr) {
					break
				}

				if attempt < maxRetries {
					log.Printf("[usenet] retryable connection error (attempt %d/%d): %v",
						attempt+1, maxRetries+1, connectErr)

					// Wait before retry with increasing delay
					delay := retryDelay * time.Duration(attempt+1)
					select {
					case <-ctx.Done():
						sendErr(fmt.Errorf("connect to usenet server: %w", ctx.Err()))
						cancel()
						return
					case <-time.After(delay):
					}
				}
			}

			if connectErr != nil {
				sendErr(fmt.Errorf("connect to usenet server: %w", connectErr))
				cancel()
				return
			}
			defer func() {
				if client != nil {
					client.Close()
				}
			}()

			for {
				select {
				case <-ctx.Done():
					return
				case segmentID, ok := <-segmentCh:
					if !ok {
						return
					}

					var (
						okArticle bool
						probe     articleProbe
					)
					var lastErr error

					// Try with retries for transient NNTP errors (502, etc.)
					for attempt := 0; attempt <= maxRetries; attempt++ {
						probe, okArticle, lastErr = client.ProbeArticle(ctx, segmentID)
						if lastErr == nil {
							break
						}

						// Check if this is a retryable NNTP error
						if !isRetryableNNTPError(lastErr) {
							break
						}

						if attempt < maxRetries {
							log.Printf("[usenet] retryable error on segment %s (attempt %d/%d): %v",
								segmentID, attempt+1, maxRetries+1, lastErr)

							// Wait before retry
							select {
							case <-ctx.Done():
								return
							case <-time.After(retryDelay):
							}

							// Get fresh connection for retry
							if err := getClient(); err != nil {
								lastErr = fmt.Errorf("reconnect failed: %w", err)
								break
							}
						}
					}

					if lastErr != nil {
						sendErr(fmt.Errorf("check article %s: %w", segmentID, lastErr))
						cancel()
						return
					}
					if okArticle {
						mu.Lock()
						found[segmentID] = probe
						mu.Unlock()
						continue
					}
					mu.Lock()
					missing = append(missing, segmentID)
					mu.Unlock()
				}
			}
		}()
	}

	go func() {
		defer close(segmentCh)
		for _, segmentID := range segments {
			select {
			case <-ctx.Done():
				return
			case segmentCh <- segmentID:
			}
		}
	}()

	wg.Wait()

	select {
	case err := <-errCh:
		return nil, nil, err
	default:
	}

	// A pass that ended because a deadline fired while no worker reported an
	// error (workers exit silently on ctx.Done) must surface as a failure, not
	// a partial-coverage verdict that could falsely reject a healthy release.
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("usenet provider check aborted: %w", err)
	}

	return uniqueStrings(missing), found, nil
}

func uniqueStrings(values []string) []string {
	if len(values) <= 1 {
		return values
	}

	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, exists := seen[v]; exists {
			continue
		}
		seen[v] = struct{}{}
		result = append(result, v)
	}

	return result
}

// isRetryableNNTPError returns true if the error is a transient NNTP error
// that may succeed on retry with a fresh connection.
// NNTP 502 = "Service temporarily unavailable" / "Too many connections"
// NNTP 503 = "Program fault - command not performed"
func isRetryableNNTPError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	// Check for specific NNTP error codes that are transient
	if strings.Contains(errStr, "502") ||
		strings.Contains(errStr, "503") ||
		strings.Contains(errStr, "connection reset") ||
		strings.Contains(errStr, "broken pipe") ||
		strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "i/o timeout") {
		return true
	}
	return false
}

func filterEnabledUsenetProviders(providers []config.UsenetSettings) []config.UsenetSettings {
	enabled := make([]config.UsenetSettings, 0, len(providers))
	for _, provider := range providers {
		if !provider.Enabled {
			continue
		}
		if strings.TrimSpace(provider.Host) == "" {
			continue
		}
		enabled = append(enabled, provider)
	}
	return enabled
}

func deriveNZBFileName(resp *http.Response, downloadURL, title string) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if name := parseFileNameFromContentDisposition(cd); name != "" {
			return ensureNZBExtension(name)
		}
	}

	if parsed, err := url.Parse(downloadURL); err == nil && parsed.Path != "" {
		parts := strings.Split(parsed.Path, "/")
		candidate := parts[len(parts)-1]
		if candidate != "" {
			return ensureNZBExtension(candidate)
		}
	}

	if trimmed := strings.TrimSpace(title); trimmed != "" {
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
		}, trimmed)
		if safe != "" {
			return ensureNZBExtension(safe)
		}
	}

	return ensureNZBExtension("novastream")
}

func parseFileNameFromContentDisposition(cd string) string {
	params := strings.Split(cd, ";")
	for _, part := range params {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), "filename=") {
			value := strings.TrimPrefix(part, "filename=")
			value = strings.Trim(value, "\"")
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

// sortByNumber orders a file's segments by their NZB numbers when every
// segment has one, and notes whether they run 1..n without gaps.
func sortByNumber(f *nzbFileSegments) {
	for _, n := range f.Numbers {
		if n <= 0 {
			return
		}
	}
	idx := make([]int, len(f.Segments))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return f.Numbers[idx[a]] < f.Numbers[idx[b]] })
	segs := make([]string, len(idx))
	nums := make([]int, len(idx))
	for i, j := range idx {
		segs[i], nums[i] = f.Segments[j], f.Numbers[j]
	}
	f.Segments, f.Numbers = segs, nums
	f.NumberedFromOne = len(nums) > 0
	for i, n := range nums {
		if n != i+1 {
			f.NumberedFromOne = false
			break
		}
	}
}

func subjectFileName(subject string) string {
	name := strings.ToLower(extractSubjectFileName(subject))
	if name == "" {
		name = strings.ToLower(subject)
	}
	return name
}

// isIgnoredSubject reports files that never carry the release: repair and
// check files, info files and pictures.
func isIgnoredSubject(subject string) bool {
	name := subjectFileName(subject)
	for _, suffix := range []string{
		".par2", ".sfv", ".srr", ".srs", ".nfo", ".txt", ".url",
		".jpg", ".jpeg", ".png", ".gif", ".bmp",
	} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func isLikelyPayloadSubject(subject string) bool {
	if isIgnoredSubject(subject) {
		return false
	}
	name := subjectFileName(subject)
	for _, suffix := range []string{
		".mkv", ".mp4", ".m4v", ".avi", ".mov", ".wmv", ".ts", ".m2ts", ".iso",
		".rar", ".7z", ".zip",
	} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return isSplitArchiveName(name)
}

var numberedVolumeRE = regexp.MustCompile(`\.\d{3}$`)

func primariesFirst(providers []config.UsenetSettings) []config.UsenetSettings {
	out := make([]config.UsenetSettings, 0, len(providers))
	for _, backup := range []bool{false, true} {
		for _, p := range providers {
			if p.Backup == backup {
				out = append(out, p)
			}
		}
	}
	return out
}

// probeWeight is the share of probeSem one probe takes: health checks run
// at most a quarter of the configured connections at once (2 to 16).
func probeWeight(providers []config.UsenetSettings) int64 {
	conns := 0
	for _, p := range providers {
		conns += p.Connections
	}
	limit := min(max(conns/4, 2), maxConcurrentProbes)
	return probeSemSize / int64(limit)
}
