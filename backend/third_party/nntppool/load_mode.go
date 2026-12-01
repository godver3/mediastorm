package nntppool

import (
	"context"
	"math"
	"sort"
	"strings"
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
	// limit / (1 - its recent miss rate). A server with free connections and
	// fast articles is asked first; a slow server only gets requests once the
	// fast ones are busy, and a server that keeps answering "no such
	// article" or failing is asked after the ones that deliver. Measurements
	// fade over about a minute, so a server judged slow or missing is tried
	// again. Equal scores rotate. Backup providers are never balanced: they
	// keep list order, after the primaries.
	LoadModeBalanced LoadMode = "balanced"
)

// ParseLoadMode reads a config value (case-insensitive); anything but
// "balanced" is fill.
func ParseLoadMode(s string) LoadMode {
	if LoadMode(strings.ToLower(strings.TrimSpace(s))) == LoadModeBalanced {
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
		miss := make([]float64, n)
		fade := make([]float64, n)
		now := nowFunc()
		for i, pp := range primaries {
			speed[i], miss[i], fade[i] = p.providerStats(pp.provider.ID(), now)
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
			// An old "slow" verdict fades back toward the fastest server,
			// so a server that had one bad fetch is asked (and measured)
			// again instead of never.
			if s > known {
				s = known + (s-known)*fade[i]
			}
			m := min(miss[i]*fade[i], maxMissRate)
			score[i] = float64(used+1) * s / float64(limit) / (1 - m)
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

// acquireOrdered is acquireOrderedNote without failure notes.
func acquireOrdered(ctx context.Context, ordered []*providerPool) (*puddle.Resource[*internalConnection], error) {
	return acquireOrderedNote(ctx, ordered, nil)
}

// acquireOrderedNote takes a connection from the first provider in order that is
// not full; dialFailed (when set) is told about a provider whose connection
// could not be opened. When every provider is full it waits on all of them and takes the
// first connection that frees up (it used to wait on the first provider only,
// even when another one freed a connection sooner).
func acquireOrderedNote(
	ctx context.Context,
	ordered []*providerPool,
	dialFailed func(*providerPool),
) (*puddle.Resource[*internalConnection], error) {
	for _, pp := range ordered {
		if providerFull(pp) {
			continue
		}
		res, err := pp.connectionPool.Acquire(ctx)
		if err != nil && dialFailed != nil && ctx.Err() == nil {
			dialFailed(pp)
		}
		return res, err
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

// providerSpeed is a provider's recent time per MB of article body and
// share of requests it missed or failed, as exponential moving averages
// (float64 bits), and when it was last measured (unix nanoseconds).
type providerSpeed struct {
	msPerMB  atomic.Uint64
	missRate atomic.Uint64
	lastNs   atomic.Int64
}

const (
	speedAlpha    = 0.2
	speedMinBytes = 64 << 10 // smaller bodies are mostly round trip
	// statsFade: measurements count less with age (weight e^(-age/statsFade)).
	statsFade = time.Minute
	// maxMissRate caps the miss penalty at 20x, so a server that is
	// missing everything is still asked once the others are busy enough.
	maxMissRate = 0.95
)

// nowFunc is the clock for measurement ages (tests move it).
var nowFunc = time.Now

func (p *connectionPool) providerSpeedFor(providerID string) *providerSpeed {
	v, _ := p.speeds.LoadOrStore(providerID, &providerSpeed{})
	return v.(*providerSpeed)
}

// ewma moves the float64 in a toward sample by alpha.
func ewma(a *atomic.Uint64, sample, alpha float64, firstIsSample bool) {
	for {
		old := a.Load()
		cur := math.Float64frombits(old)
		next := cur + alpha*(sample-cur)
		if firstIsSample && cur <= 0 {
			next = sample
		}
		if a.CompareAndSwap(old, math.Float64bits(next)) {
			return
		}
	}
}

// recordMiss notes a request a provider answered "no such article" or failed.
func (p *connectionPool) recordMiss(providerID string) {
	ps := p.providerSpeedFor(providerID)
	ewma(&ps.missRate, 1, speedAlpha, false)
	ps.lastNs.Store(nowFunc().UnixNano())
}

// providerStats returns a provider's time per MB (0 = unmeasured), miss
// rate, and the weight its measurements still carry at now.
func (p *connectionPool) providerStats(providerID string, now time.Time) (msPerMB, missRate, fade float64) {
	v, ok := p.speeds.Load(providerID)
	if !ok {
		return 0, 0, 1
	}
	ps := v.(*providerSpeed)
	fade = 1
	if last := ps.lastNs.Load(); last > 0 {
		if age := now.Sub(time.Unix(0, last)); age > 0 {
			fade = math.Exp(-float64(age) / float64(statsFade))
		}
	}
	return math.Float64frombits(ps.msPerMB.Load()), math.Float64frombits(ps.missRate.Load()), fade
}

// recordSpeed notes how long a successful body took on a provider.
func (p *connectionPool) recordSpeed(providerID string, n int64, d time.Duration) {
	if n < speedMinBytes || d <= 0 {
		return
	}
	sample := float64(d.Microseconds()) / 1000 / (float64(n) / (1 << 20))
	ps := p.providerSpeedFor(providerID)
	ewma(&ps.msPerMB, sample, speedAlpha, true)
	ewma(&ps.missRate, 0, speedAlpha, false)
	ps.lastNs.Store(nowFunc().UnixNano())
}

// msPerMB returns a provider's recent time per MB, or 0 when unmeasured.
func (p *connectionPool) msPerMB(providerID string) float64 {
	if v, ok := p.speeds.Load(providerID); ok {
		return math.Float64frombits(v.(*providerSpeed).msPerMB.Load())
	}
	return 0
}
