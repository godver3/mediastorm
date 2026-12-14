package apiusage

import (
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	outboundRetention       = 7 * 24 * time.Hour
	outboundWindowRetention = 24 * time.Hour
)

type EndpointUsage struct {
	Key             string    `json:"key"`
	Label           string    `json:"label"`
	Group           string    `json:"group"`
	Method          string    `json:"method"`
	Path            string    `json:"path"`
	Count           int64     `json:"count"`
	SuccessCount    int64     `json:"successCount"`
	FailureCount    int64     `json:"failureCount"`
	LastStatus      int       `json:"lastStatus"`
	LastDurationMS  int64     `json:"lastDurationMs"`
	TotalDurationMS int64     `json:"totalDurationMs"`
	LastCalledAt    time.Time `json:"lastCalledAt"`
}

type OutboundUsage struct {
	Key             string    `json:"key"`
	Provider        string    `json:"provider"`
	Operation       string    `json:"operation"`
	Method          string    `json:"method"`
	Host            string    `json:"host"`
	LastPath        string    `json:"lastPath"`
	Count           int64     `json:"count"`
	LastHourCount   int64     `json:"lastHourCount"`
	Last24HourCount int64     `json:"last24HourCount"`
	SuccessCount    int64     `json:"successCount"`
	FailureCount    int64     `json:"failureCount"`
	LastStatus      int       `json:"lastStatus"`
	LastDurationMS  int64     `json:"lastDurationMs"`
	TotalDurationMS int64     `json:"totalDurationMs"`
	LastCalledAt    time.Time `json:"lastCalledAt"`
}

type outboundEvent struct {
	Key        string    `json:"key"`
	Provider   string    `json:"provider"`
	Operation  string    `json:"operation"`
	Method     string    `json:"method"`
	Host       string    `json:"host"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	DurationMS int64     `json:"durationMs"`
	At         time.Time `json:"at"`
}

type Tracker struct {
	mu             sync.RWMutex
	endpoints      map[string]EndpointUsage
	outbound       map[string]OutboundUsage
	outboundEvents []outboundEvent
	storageDir     string
	storageMu      sync.Mutex
}

type trackedRoundTripper struct {
	base      http.RoundTripper
	provider  string
	operation string
}

var globalTracker = &Tracker{
	endpoints: make(map[string]EndpointUsage),
	outbound:  make(map[string]OutboundUsage),
}

func GetTracker() *Tracker {
	return globalTracker
}

func ConfigureStorage(cacheDir string) {
	GetTracker().ConfigureStorage(cacheDir)
}

// ConfigureStorageAsync restores persisted outbound usage without blocking
// server readiness. Events recorded while the restore is in flight are merged
// into the restored state before persistence is activated.
func ConfigureStorageAsync(cacheDir string) {
	GetTracker().configureStorageAsync(cacheDir)
}

func TrackClient(client *http.Client, provider, operation string) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	clone := *client
	base := clone.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	if _, ok := base.(*trackedRoundTripper); !ok {
		clone.Transport = &trackedRoundTripper{
			base:      base,
			provider:  provider,
			operation: operation,
		}
	}
	return &clone
}

func (t *trackedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	startedAt := time.Now()
	resp, err := base.RoundTrip(req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	rawURL := ""
	method := ""
	if req != nil {
		method = req.Method
		if req.URL != nil {
			rawURL = req.URL.String()
		}
	}
	GetTracker().RecordOutbound(t.provider, t.operation, method, rawURL, status, time.Since(startedAt))
	return resp, err
}

func (t *Tracker) ConfigureStorage(cacheDir string) {
	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir == "" {
		cacheDir = "cache"
	}
	storageDir := filepath.Join(cacheDir, "api-usage")
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		log.Printf("[apiusage] warning: failed to create usage cache dir %s: %v", storageDir, err)
		return
	}

	t.mu.Lock()
	t.storageDir = storageDir
	t.mu.Unlock()

	if err := t.loadOutboundEvents(time.Now()); err != nil {
		log.Printf("[apiusage] warning: failed to load usage cache: %v", err)
	}
	if err := t.pruneOutboundFiles(time.Now()); err != nil {
		log.Printf("[apiusage] warning: failed to prune usage cache: %v", err)
	}
}

func (t *Tracker) configureStorageAsync(cacheDir string) <-chan struct{} {
	done := make(chan struct{})
	cacheDir = strings.TrimSpace(cacheDir)
	if cacheDir == "" {
		cacheDir = "cache"
	}
	storageDir := filepath.Join(cacheDir, "api-usage")
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		log.Printf("[apiusage] warning: failed to create usage cache dir %s: %v", storageDir, err)
		close(done)
		return done
	}

	go func() {
		defer close(done)
		now := time.Now()
		loaded := &Tracker{
			outbound:   make(map[string]OutboundUsage),
			storageDir: storageDir,
		}
		if err := loaded.loadOutboundEvents(now); err != nil {
			log.Printf("[apiusage] warning: failed to load usage cache: %v", err)
		}

		loaded.mu.RLock()
		loadedOutbound := loaded.outbound
		loadedEvents := loaded.outboundEvents
		loaded.mu.RUnlock()
		if loadedOutbound == nil {
			loadedOutbound = make(map[string]OutboundUsage)
		}

		// storageDir remains unset on the live tracker until the historical load
		// finishes, so currentEvents cannot already be present in the files that
		// were just read and can be merged without double counting.
		t.mu.Lock()
		currentEvents := append([]outboundEvent(nil), t.outboundEvents...)
		for _, event := range currentEvents {
			recordLoadedOutboundUsage(loadedOutbound, event)
		}
		loadedEvents = append(loadedEvents, currentEvents...)
		sort.Slice(loadedEvents, func(i, j int) bool {
			return loadedEvents[i].At.Before(loadedEvents[j].At)
		})
		t.outbound = loadedOutbound
		t.outboundEvents = loadedEvents
		t.storageDir = storageDir
		t.mu.Unlock()

		// Persist the small number of events recorded during restore now that
		// storage is active. New events serialize behind these writes.
		t.storageMu.Lock()
		for _, event := range currentEvents {
			if err := appendOutboundEvent(storageDir, event); err != nil {
				log.Printf("[apiusage] warning: failed to persist startup usage event: %v", err)
			}
		}
		t.storageMu.Unlock()

		if err := t.pruneOutboundFiles(now); err != nil {
			log.Printf("[apiusage] warning: failed to prune usage cache: %v", err)
		}
	}()
	return done
}

func (t *Tracker) Record(key, label, group, method, path string, status int, duration time.Duration) {
	if key == "" {
		return
	}
	if status == 0 {
		status = http.StatusOK
	}
	durationMS := duration.Milliseconds()
	if durationMS < 0 {
		durationMS = 0
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.endpoints == nil {
		t.endpoints = make(map[string]EndpointUsage)
	}

	entry := t.endpoints[key]
	entry.Key = key
	entry.Label = label
	entry.Group = group
	entry.Method = method
	entry.Path = path
	entry.Count++
	if status >= 400 {
		entry.FailureCount++
	} else {
		entry.SuccessCount++
	}
	entry.LastStatus = status
	entry.LastDurationMS = durationMS
	entry.TotalDurationMS += durationMS
	entry.LastCalledAt = time.Now()
	t.endpoints[key] = entry
}

func (t *Tracker) RecordOutbound(provider, operation, method, rawURL string, status int, duration time.Duration) {
	t.recordOutboundAt(time.Now(), provider, operation, method, rawURL, status, duration, true)
}

func (t *Tracker) recordOutboundAt(now time.Time, provider, operation, method, rawURL string, status int, duration time.Duration, persist bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		provider = "unknown"
	}
	operation = strings.TrimSpace(operation)
	if operation == "" {
		operation = "request"
	}
	method = strings.TrimSpace(method)
	if method == "" {
		method = http.MethodGet
	}

	host := ""
	path := ""
	if parsed, err := url.Parse(rawURL); err == nil {
		host = strings.ToLower(parsed.Hostname())
		path = sanitizePath(parsed.EscapedPath())
	}
	if host == "" {
		host = "unknown"
	}
	if path == "" {
		path = "/"
	}

	durationMS := duration.Milliseconds()
	if durationMS < 0 {
		durationMS = 0
	}
	key := strings.ToLower(provider) + "|" + strings.ToLower(operation) + "|" + strings.ToUpper(method) + "|" + host

	event := outboundEvent{
		Key:        key,
		Provider:   provider,
		Operation:  operation,
		Method:     strings.ToUpper(method),
		Host:       host,
		Path:       path,
		Status:     status,
		DurationMS: durationMS,
		At:         now,
	}

	t.mu.Lock()
	if t.outbound == nil {
		t.outbound = make(map[string]OutboundUsage)
	}

	entry := t.outbound[key]
	entry.Key = key
	entry.Provider = provider
	entry.Operation = operation
	entry.Method = strings.ToUpper(method)
	entry.Host = host
	entry.LastPath = path
	entry.Count++
	if status > 0 && status < 400 {
		entry.SuccessCount++
	} else {
		entry.FailureCount++
	}
	entry.LastStatus = status
	entry.LastDurationMS = durationMS
	entry.TotalDurationMS += durationMS
	entry.LastCalledAt = now
	t.outbound[key] = entry

	t.outboundEvents = append(t.outboundEvents, event)
	cutoff := now.Add(-24 * time.Hour)
	keepFrom := 0
	for keepFrom < len(t.outboundEvents) && t.outboundEvents[keepFrom].At.Before(cutoff) {
		keepFrom++
	}
	if keepFrom > 0 {
		t.outboundEvents = append([]outboundEvent(nil), t.outboundEvents[keepFrom:]...)
	}
	storageDir := t.storageDir
	t.mu.Unlock()

	if persist && storageDir != "" {
		t.storageMu.Lock()
		defer t.storageMu.Unlock()
		if err := appendOutboundEvent(storageDir, event); err != nil {
			log.Printf("[apiusage] warning: failed to persist usage event: %v", err)
		}
	}
}

func sanitizePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" || path == "/" {
		return path
	}
	leadingSlash := strings.HasPrefix(path, "/")
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		lower := strings.ToLower(part)
		if len(part) > 64 ||
			strings.Contains(lower, "apikey") ||
			strings.Contains(lower, "api_key") ||
			strings.Contains(lower, "token") ||
			strings.Contains(lower, "password") ||
			strings.Contains(lower, "secret") ||
			strings.Contains(lower, "authorization") ||
			strings.Contains(lower, "bearer") {
			parts[i] = "[redacted]"
		}
	}
	sanitized := strings.Join(parts, "/")
	if leadingSlash && !strings.HasPrefix(sanitized, "/") {
		sanitized = "/" + sanitized
	}
	return sanitized
}

func (t *Tracker) Snapshot() []EndpointUsage {
	t.mu.RLock()
	defer t.mu.RUnlock()

	entries := make([]EndpointUsage, 0, len(t.endpoints))
	for _, entry := range t.endpoints {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Group != entries[j].Group {
			return entries[i].Group < entries[j].Group
		}
		return entries[i].Label < entries[j].Label
	})
	return entries
}

func (t *Tracker) SnapshotOutbound() []OutboundUsage {
	return t.snapshotOutboundAt(time.Now())
}

func (t *Tracker) snapshotOutboundAt(now time.Time) []OutboundUsage {
	t.mu.RLock()
	defer t.mu.RUnlock()

	hourCutoff := now.Add(-1 * time.Hour)
	dayCutoff := now.Add(-24 * time.Hour)
	hourCounts := make(map[string]int64)
	dayCounts := make(map[string]int64)
	for _, event := range t.outboundEvents {
		if !event.At.Before(dayCutoff) {
			dayCounts[event.Key]++
		}
		if !event.At.Before(hourCutoff) {
			hourCounts[event.Key]++
		}
	}

	entries := make([]OutboundUsage, 0, len(t.outbound))
	for key, entry := range t.outbound {
		entry.LastHourCount = hourCounts[key]
		entry.Last24HourCount = dayCounts[key]
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Last24HourCount != entries[j].Last24HourCount {
			return entries[i].Last24HourCount > entries[j].Last24HourCount
		}
		if entries[i].Provider != entries[j].Provider {
			return entries[i].Provider < entries[j].Provider
		}
		return entries[i].Operation < entries[j].Operation
	})
	return entries
}
