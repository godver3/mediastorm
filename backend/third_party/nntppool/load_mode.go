package nntppool

import (
	"context"
	"math"
	"sort"
	"sync/atomic"
	"time"

	"github.com/jackc/puddle/v2"
)

// LoadMode says how requests are spread over the providers.
type LoadMode string

const (
	// LoadModeFill asks providers in list order and takes the first one with
	// a free connection: the first server carries the load until it is full,
	// the next ones only take overflow. This is the default ("" means fill).
	LoadModeFill LoadMode = "fill"
	// LoadModeBalanced asks first the primary expected to deliver soonest:
	// (connections in use + 1) x its recent time per MB / its connection
	// limit. A server with free connections and fast articles is asked
	// first; a slow server only gets requests once the fast ones are busy.
	// Equal scores rotate. Backup providers are never balanced: they keep
	// list order, after the primaries.
	LoadModeBalanced LoadMode = "balanced"
)

// ParseLoadMode reads a config value; anything but "balanced" is fill.
func ParseLoadMode(s string) LoadMode {
	if LoadMode(s) == LoadModeBalanced {
		return LoadModeBalanced
	}
	return LoadModeFill
}

// LoadModeSetter is implemented by pools whose load mode can change at
// runtime without a rebuild.
type LoadModeSetter interface {
	SetLoadMode(LoadMode)
}

// SetLoadMode switches how providers share requests. Safe at any time.
func (p *connectionPool) SetLoadMode(mode LoadMode) {
	p.loadMode.Store(string(ParseLoadMode(string(mode))))
}

func (p *connectionPool) currentLoadMode() LoadMode {
	if v, ok := p.loadMode.Load().(string); ok {
		return LoadMode(v)
	}
	return LoadModeFill
}

// providerLoad returns (connections in use or being dialed, limit).
func providerLoad(pp *providerPool) (int64, int64) {
	st := pp.connectionPool.Stat()
	return int64(st.AcquiredResources() + st.ConstructingResources()), int64(pp.provider.MaxConnections)
}

func providerFull(pp *providerPool) bool {
	used, limit := providerLoad(pp)
	return limit > 0 && used >= limit
}

// orderProviders returns the candidates in the order to try them. Fill keeps
// list order. Balanced puts primaries first, sorted by load ratio, starting
// the scan of equal loads at a rotating position, then backups in list order.
func (p *connectionPool) orderProviders(cp []*providerPool) []*providerPool {
	if p.currentLoadMode() != LoadModeBalanced || len(cp) < 2 {
		return cp
	}

	primaries := make([]*providerPool, 0, len(cp))
	backups := make([]*providerPool, 0)
	for _, pp := range cp {
		if pp.provider.IsBackupProvider {
			backups = append(backups, pp)
		} else {
			primaries = append(primaries, pp)
		}
	}

	n := len(primaries)
	if n > 1 {
		score := make([]float64, n)
		known := math.Inf(1)
		speed := make([]float64, n)
		for i, pp := range primaries {
			speed[i] = p.msPerMB(pp.provider.ID())
			if speed[i] > 0 {
				known = min(known, speed[i])
			}
		}
		for i, pp := range primaries {
			used, limit := providerLoad(pp)
			if limit <= 0 {
				limit = 1
			}
			// Unmeasured servers count as fast as the fastest known one,
			// so they get tried and measured.
			s := speed[i]
			if s <= 0 {
				s = known
			}
			if math.IsInf(s, 1) {
				s = 1
			}
			score[i] = float64(used+1) * s / float64(limit)
		}
		start := int(p.rotation.Add(1) % uint64(n))
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(a, b int) bool {
			i, j := idx[a], idx[b]
			if score[i] != score[j] {
				return score[i] < score[j]
			}
			return (i-start+n)%n < (j-start+n)%n
		})
		sorted := make([]*providerPool, n)
		for k, i := range idx {
			sorted[k] = primaries[i]
		}
		primaries = sorted
	}

	return append(primaries, backups...)
}

// acquireOrdered takes a connection from the first provider in order that is
// not full. When every provider is full it waits on all of them and takes the
// first connection that frees up (it used to wait on the first provider only,
// even when another one freed a connection sooner).
func acquireOrdered(
	ctx context.Context,
	ordered []*providerPool,
) (*puddle.Resource[*internalConnection], error) {
	for _, pp := range ordered {
		if providerFull(pp) {
			continue
		}
		return pp.connectionPool.Acquire(ctx)
	}

	if len(ordered) == 1 {
		return ordered[0].connectionPool.Acquire(ctx)
	}

	type result struct {
		res *puddle.Resource[*internalConnection]
		err error
	}
	waitCtx, cancel := context.WithCancel(ctx)
	results := make(chan result, len(ordered))
	for _, pp := range ordered {
		go func(pp *providerPool) {
			res, err := pp.connectionPool.Acquire(waitCtx)
			results <- result{res, err}
		}(pp)
	}

	var firstErr error
	for received := 1; received <= len(ordered); received++ {
		r := <-results
		if r.err == nil {
			cancel()
			// Hand back any connection the other waiters still get.
			if rest := len(ordered) - received; rest > 0 {
				go func() {
					for range rest {
						if late := <-results; late.err == nil {
							late.res.Release()
						}
					}
				}()
			}
			return r.res, nil
		}
		if firstErr == nil {
			firstErr = r.err
		}
	}
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, firstErr
}

// providerSpeed is a provider's recent time per MB of article body, as an
// exponential moving average (float64 bits).
type providerSpeed struct{ msPerMB atomic.Uint64 }

const (
	speedAlpha    = 0.2
	speedMinBytes = 64 << 10 // smaller bodies are mostly round trip
)

// recordSpeed notes how long a successful body took on a provider.
func (p *connectionPool) recordSpeed(providerID string, n int64, d time.Duration) {
	if n < speedMinBytes || d <= 0 {
		return
	}
	sample := float64(d.Microseconds()) / 1000 / (float64(n) / (1 << 20))
	v, _ := p.speeds.LoadOrStore(providerID, &providerSpeed{})
	ps := v.(*providerSpeed)
	for {
		old := ps.msPerMB.Load()
		cur := math.Float64frombits(old)
		next := sample
		if cur > 0 {
			next = cur + speedAlpha*(sample-cur)
		}
		if ps.msPerMB.CompareAndSwap(old, math.Float64bits(next)) {
			return
		}
	}
}

// msPerMB returns a provider's recent time per MB, or 0 when unmeasured.
func (p *connectionPool) msPerMB(providerID string) float64 {
	if v, ok := p.speeds.Load(providerID); ok {
		return math.Float64frombits(v.(*providerSpeed).msPerMB.Load())
	}
	return 0
}
