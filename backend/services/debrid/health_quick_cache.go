package debrid

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"novastream/config"
	"novastream/models"
)

func (s *HealthService) checkQuickCacheAcrossProvidersBulk(ctx context.Context, settings config.Settings, results []models.NZBResult) ([]*DebridHealthCheck, bool) {
	out := make([]*DebridHealthCheck, len(results))
	hashIndexes := make(map[string][]int)
	hashes := make([]string, 0, len(results))
	for i, result := range results {
		infoHash := quickCacheInfoHash(result)
		if result.Attributes["preresolved"] == "true" {
			out[i] = &DebridHealthCheck{
				Healthy:      false,
				Status:       "skipped",
				Cached:       false,
				Provider:     result.Attributes["tracker"],
				ErrorMessage: "quick cache check unavailable for pre-resolved streams",
			}
			continue
		}
		if infoHash == "" {
			out[i] = &DebridHealthCheck{
				Healthy:      false,
				Status:       "skipped",
				Cached:       false,
				ErrorMessage: "quick cache check requires an info hash",
			}
			continue
		}
		if _, ok := hashIndexes[infoHash]; !ok {
			hashes = append(hashes, infoHash)
		}
		hashIndexes[infoHash] = append(hashIndexes[infoHash], i)
	}

	if len(hashes) == 0 {
		return out, true
	}

	type quickProvider struct {
		name   string
		client Provider
	}
	providers := make([]quickProvider, 0, len(settings.Streaming.DebridProviders))
	for i := range settings.Streaming.DebridProviders {
		providerConfig := &settings.Streaming.DebridProviders[i]
		if !providerConfig.Enabled || strings.TrimSpace(providerConfig.APIKey) == "" {
			continue
		}
		client, err := NewProviderFromSettings(*providerConfig)
		if err != nil {
			log.Printf("[debrid-health] skipping provider %q: %v", providerConfig.Name, err)
			continue
		}
		providers = append(providers, quickProvider{name: client.Name(), client: client})
	}
	if len(providers) == 0 {
		return nil, false
	}

	type providerResult struct {
		name   string
		cached map[string]bool
		errors map[string]error
	}
	resultCh := make(chan providerResult, len(providers))
	for _, provider := range providers {
		go func(provider quickProvider) {
			result := providerResult{name: provider.name, cached: make(map[string]bool), errors: make(map[string]error)}
			if bulkClient, ok := provider.client.(InstantAvailabilityBulkProvider); ok {
				cached, err := bulkClient.CheckInstantAvailabilityBulk(ctx, hashes)
				if err != nil {
					for _, hash := range hashes {
						result.errors[hash] = err
					}
				} else {
					result.cached = cached
				}
			} else {
				for i, hash := range hashes {
					cached, err := provider.client.CheckInstantAvailability(ctx, hash)
					if err != nil {
						result.errors[hash] = err
						// Every remaining hash would fail the same way: stop instead of
						// spending the caller's budget on calls that cannot succeed.
						if errors.Is(err, ErrInstantAvailabilityUnsupported) || ctx.Err() != nil {
							for _, rest := range hashes[i+1:] {
								result.errors[rest] = err
							}
							break
						}
						continue
					}
					result.cached[hash] = cached
				}
			}
			// A provider without a live lookup still knows the hashes it recently
			// reported as not cached; report those as a definite miss so ranking
			// and "not cached on any provider" stay accurate without an upload.
			for hash := range result.errors {
				if IsRecentlyUncached(provider.name, hash) {
					delete(result.errors, hash)
					result.cached[hash] = false
				}
			}
			logQuickCacheProviderErrors(provider.name, len(hashes), result.errors)
			resultCh <- result
		}(provider)
	}

	winner := make(map[string]string, len(hashes))
	successes := make(map[string]int, len(hashes))
	errorsByHash := make(map[string][]string, len(hashes))
	for range providers {
		providerResult := <-resultCh
		for _, hash := range hashes {
			if err := providerResult.errors[hash]; err != nil {
				errorsByHash[hash] = append(errorsByHash[hash], fmt.Sprintf("%s: %v", providerResult.name, err))
				continue
			}
			successes[hash]++
			if providerResult.cached[strings.ToLower(hash)] && winner[hash] == "" {
				winner[hash] = providerResult.name
			}
		}
	}

	for _, hash := range hashes {
		cachedProvider := winner[hash]
		cached := cachedProvider != ""
		status := "cached"
		errorMessage := ""
		providerName := cachedProvider
		if !cached && successes[hash] == len(providers) {
			status = "not_cached"
			providerName = "all"
		} else if !cached {
			status = "skipped"
			providerName = "multiple"
			errorMessage = "cache status unknown on one or more providers: " + strings.Join(errorsByHash[hash], "; ")
		}
		log.Printf("[debrid-health] multi-provider quick cache check hash=%s cached=%t provider=%s successes=%d/%d", hash, cached, providerName, successes[hash], len(providers))
		for _, index := range hashIndexes[hash] {
			out[index] = &DebridHealthCheck{
				Healthy:      cached,
				Status:       status,
				Cached:       cached,
				Provider:     providerName,
				InfoHash:     hash,
				ErrorMessage: errorMessage,
			}
		}
	}

	return out, true
}

// quickCacheUnsupportedLogged records providers whose missing cache lookup has
// already been logged, so the permanent condition is reported once per process.
var quickCacheUnsupportedLogged sync.Map

// logQuickCacheProviderErrors summarizes one provider's failed quick cache
// lookups. Without it a provider that never answers only shows up as a
// successes=1/2 count on each hash.
func logQuickCacheProviderErrors(provider string, total int, errs map[string]error) {
	var sample error
	for _, err := range errs {
		sample = err
		break
	}
	if sample == nil {
		return
	}
	if errors.Is(sample, ErrInstantAvailabilityUnsupported) {
		if _, seen := quickCacheUnsupportedLogged.LoadOrStore(provider, true); !seen {
			log.Printf("[debrid-health] %s has no quick cache lookup; its cache status stays unknown in quick checks", provider)
		}
		return
	}
	log.Printf("[debrid-health] %s quick cache check failed for %d/%d hash(es): %v", provider, len(errs), total, sample)
}
