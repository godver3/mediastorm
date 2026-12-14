package usenet

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/config"
)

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
