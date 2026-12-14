package usenet

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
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

	key := healthCacheKey(nzbMeta, enabledProviders, viaPool)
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

var numberedVolumeRE = regexp.MustCompile(`\.\d{3}$`)
