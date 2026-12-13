package usenet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/models"
)

const (
	// Verdicts are kept a while: the prequeue, playback and manual checks
	// often ask about the same release within minutes. "Could not decide"
	// is never kept.
	healthyVerdictTTL   = 20 * time.Minute
	unhealthyVerdictTTL = 30 * time.Minute
	maxCachedVerdicts   = 2048
)

type cachedVerdict struct {
	result  models.NZBHealthCheck
	expires time.Time
}

// healthCache remembers health check verdicts per NZB and provider set,
// and runs concurrent checks of the same NZB once.
type healthCache struct {
	mu      sync.Mutex
	entries map[string]cachedVerdict
	flights map[string]*healthFlight
	now     func() time.Time
}

// healthFlight is a check in progress that callers wait for.
type healthFlight struct {
	done    chan struct{}
	result  models.NZBHealthCheck
	err     error
	waiters int
	cancel  context.CancelFunc
}

func newHealthCache() *healthCache {
	return &healthCache{entries: map[string]cachedVerdict{}, flights: map[string]*healthFlight{}, now: time.Now}
}

// healthCacheKey identifies a check: the NZB's content, the providers it
// ran against and the sampling plan version.
func healthCacheKey(nzb []byte, providers []config.UsenetSettings, viaPool bool) string {
	sum := sha256.Sum256(nzb)
	parts := make([]string, 0, len(providers))
	for _, p := range providers {
		parts = append(parts, strings.ToLower(p.Host)+":"+strconv.Itoa(p.Port)+"+"+p.Username)
	}
	sort.Strings(parts)
	return hex.EncodeToString(sum[:16]) + "|" + strings.Join(parts, ",") + "|" + strconv.FormatBool(viaPool) + "|v" + healthSampleVersion
}

func (c *healthCache) get(key string) (models.NZBHealthCheck, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return models.NZBHealthCheck{}, false
	}
	if !c.now().Before(e.expires) {
		delete(c.entries, key)
		return models.NZBHealthCheck{}, false
	}
	return e.result, true
}

func (c *healthCache) putLocked(key string, r models.NZBHealthCheck) {
	ttl := healthyVerdictTTL
	if !r.Healthy {
		ttl = unhealthyVerdictTTL
	}
	now := c.now()
	if len(c.entries) >= maxCachedVerdicts {
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		for k := range c.entries {
			if len(c.entries) < maxCachedVerdicts {
				break
			}
			delete(c.entries, k)
		}
	}
	c.entries[key] = cachedVerdict{result: r, expires: now.Add(ttl)}
}

// cloneHealth copies a result so callers never share its slices.
func cloneHealth(r models.NZBHealthCheck) *models.NZBHealthCheck {
	out := r
	out.MissingSegments = append([]string(nil), r.MissingSegments...)
	out.CorruptSegments = append([]string(nil), r.CorruptSegments...)
	out.Warnings = append([]string(nil), r.Warnings...)
	out.AudioTracks = append([]models.NZBAudioTrack(nil), r.AudioTracks...)
	out.SubtitleTracks = append([]models.NZBSubtitleTrack(nil), r.SubtitleTracks...)
	return &out
}

// do runs check once for all concurrent callers with the same key and
// caches a verdict (never an error). The run gets its own deadline, so the
// first caller going away does not fail the others; it is cancelled only
// when every caller has gone.
func (c *healthCache) do(ctx context.Context, key string, timeout time.Duration, check func(context.Context) (models.NZBHealthCheck, error)) (models.NZBHealthCheck, error) {
	c.mu.Lock()
	// A run that finished since the caller's get has cached its verdict.
	if e, cached := c.entries[key]; cached && c.now().Before(e.expires) {
		c.mu.Unlock()
		return e.result, nil
	}
	f, ok := c.flights[key]
	if !ok {
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		f = &healthFlight{done: make(chan struct{}), cancel: cancel}
		c.flights[key] = f
		go func() {
			defer cancel()
			r, err := check(runCtx)
			c.mu.Lock()
			f.result, f.err = r, err
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			if err == nil {
				c.putLocked(key, r)
			}
			c.mu.Unlock()
			close(f.done)
		}()
	}
	f.waiters++
	c.mu.Unlock()

	select {
	case <-f.done:
		return f.result, f.err
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			// Nobody waits any more: stop the probes, and let the next
			// caller start afresh rather than join a cancelled run.
			f.cancel()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
		}
		c.mu.Unlock()
		return models.NZBHealthCheck{}, ctx.Err()
	}
}
