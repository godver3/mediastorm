package usenetpool

import (
	"context"
	"errors"
	"math"
	"net"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	nntp "github.com/javi11/nntppool/v5"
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

// SetLoadMode switches how providers share requests. Safe at any time.
func (p *pool) SetLoadMode(mode LoadMode) {
	p.loadMode.Store(ParseLoadMode(string(mode)))
}

func (p *pool) currentLoadMode() LoadMode {
	if v, ok := p.loadMode.Load().(LoadMode); ok {
		return v
	}
	return LoadModeFill
}

var (
	errNoCandidate = errors.New("usenetpool: no provider left to ask")
	errPoolClosed  = errors.New("usenetpool: pool closed")
)

// acquire takes a connection slot on the first provider, in load-mode order,
// that is a candidate (not tried yet; a backup exactly when backups is set)
// and has one free. When all candidates are busy it waits for the first slot
// that frees up on any of them. Providers that are down are skipped while
// any untried provider is up; when none is, they are asked anyway, so a
// pool whose only provider had a bad moment keeps working. avoid, if not nil, is
// taken only when no other candidate has a slot free.
func (p *pool) acquire(ctx context.Context, tried []bool, backups bool, avoid *provider) (*provider, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, errPoolClosed
		}
		now := nowFunc()
		var candidates, down []*provider
		anyUp := false
		for i, pr := range p.providers {
			if tried[i] {
				continue
			}
			isDown := pr.downUntil.After(now)
			anyUp = anyUp || !isDown
			if pr.cfg.IsBackupProvider != backups {
				continue
			}
			if isDown {
				down = append(down, pr)
			} else {
				candidates = append(candidates, pr)
			}
		}
		if len(candidates) == 0 && !anyUp {
			candidates = down
		}
		if len(candidates) == 0 {
			p.mu.Unlock()
			return nil, errNoCandidate
		}
		for _, pr := range putLast(p.orderLocked(candidates, backups), avoid) {
			if pr.inUse < pr.slots {
				pr.inUse++
				p.mu.Unlock()
				return pr, nil
			}
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *pool) release(pr *provider) {
	p.mu.Lock()
	pr.inUse--
	close(p.changed)
	p.changed = make(chan struct{})
	p.mu.Unlock()
}

// orderLocked returns the candidates in the order to try them. Fill and
// backups keep list order. Balanced sorts by score, starting the scan of
// equal scores at a rotating position. Called with p.mu held (inUse).
func (p *pool) orderLocked(cands []*provider, backups bool) []*provider {
	n := len(cands)
	if backups || n < 2 || p.currentLoadMode() != LoadModeBalanced {
		return cands
	}
	now := nowFunc()
	speed := make([]float64, n)
	miss := make([]float64, n)
	fade := make([]float64, n)
	known := math.Inf(1)
	for i, pr := range cands {
		speed[i], miss[i], fade[i] = pr.speed.stats(now)
		if speed[i] > 0 {
			known = min(known, speed[i])
		}
	}
	score := make([]float64, n)
	for i, pr := range cands {
		// Unmeasured servers count as fast as the fastest known one, so
		// they get tried and measured.
		s := speed[i]
		if s <= 0 {
			s = known
		}
		if math.IsInf(s, 1) {
			s = 1
		}
		// An old "slow" verdict fades back toward the fastest server, so a
		// server that had one bad fetch is asked (and measured) again.
		if s > known {
			s = known + (s-known)*fade[i]
		}
		m := min(miss[i]*fade[i], maxMissRate)
		score[i] = float64(pr.inUse+1) * s / float64(max(pr.slots, 1)) / (1 - m)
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
	out := make([]*provider, n)
	for k, i := range idx {
		out[k] = cands[i]
	}
	return out
}

// providerSpeed is a provider's recent time per MB of article body and share
// of requests it missed or failed, as exponential moving averages (float64
// bits), and when it was last measured (unix nanoseconds).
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
	// maxMissRate caps the miss penalty at 20x, so a server that is missing
	// everything is still asked once the others are busy enough.
	maxMissRate = 0.95
)

// nowFunc is the clock for measurement ages (tests move it).
var nowFunc = time.Now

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

// recordMiss notes a request the provider answered "no such article" or
// failed.
func (s *providerSpeed) recordMiss() {
	ewma(&s.missRate, 1, speedAlpha, false)
	s.lastNs.Store(nowFunc().UnixNano())
}

// recordSpeed notes how long a delivered body of n bytes took.
func (s *providerSpeed) recordSpeed(n int64, d time.Duration) {
	ewma(&s.missRate, 0, speedAlpha, false)
	s.lastNs.Store(nowFunc().UnixNano())
	if n < speedMinBytes || d <= 0 {
		return
	}
	ewma(&s.msPerMB, float64(d.Microseconds())/1000/(float64(n)/(1<<20)), speedAlpha, true)
}

// stats returns the time per MB (0 = unmeasured), the miss rate and the
// weight the measurements still carry at now.
func (s *providerSpeed) stats(now time.Time) (msPerMB, missRate, fade float64) {
	fade = 1
	if last := s.lastNs.Load(); last > 0 {
		if age := now.Sub(time.Unix(0, last)); age > 0 {
			fade = math.Exp(-float64(age) / float64(statsFade))
		}
	}
	return math.Float64frombits(s.msPerMB.Load()), math.Float64frombits(s.missRate.Load()), fade
}

// releaseAfter gives a slot back after d, the time v5 still needs the
// connection (see fetchFrom).
func (p *pool) releaseAfter(pr *provider, d time.Duration) {
	if d <= 0 {
		p.release(pr)
		return
	}
	time.AfterFunc(d, func() { p.release(pr) })
}

// hasAlternative reports whether a request on pr could still go to another
// provider that is up: an untried primary or backup for a primary, an
// untried backup for a backup.
func (p *pool) hasAlternative(tried []bool, pr *provider) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := nowFunc()
	for i, other := range p.providers {
		if other == pr || tried[i] || other.downUntil.After(now) {
			continue
		}
		if !pr.cfg.IsBackupProvider || other.cfg.IsBackupProvider {
			return true
		}
	}
	return false
}

const (
	// failuresBeforeDown failures in a row take a provider down; a refused
	// login or connection does at once.
	failuresBeforeDown = 3
	minDownTime        = 5 * time.Second
	maxDownTime        = 2 * time.Minute
)

// markFailure counts a failed request (not a miss) and reports whether the
// provider is down now. A down provider is skipped while others can serve
// (acquire), for a time that doubles with every further failure, so a
// provider with a dead account or an unreachable host is neither asked for
// every article nor counted as "does not have it".
func (p *pool) markFailure(pr *provider, err error) bool {
	pr.errors.Add(1)
	pr.lastFail.Store(time.Now().UnixNano())
	pr.speed.recordMiss()

	p.mu.Lock()
	defer p.mu.Unlock()
	pr.failStreak++
	fatal := providerUnusable(err)
	if !fatal && pr.failStreak < failuresBeforeDown {
		return false
	}
	step := pr.failStreak - failuresBeforeDown
	if fatal {
		step = pr.failStreak - 1
	}
	d := min(minDownTime<<min(max(step, 0), 6), maxDownTime)
	now := nowFunc()
	if !pr.downUntil.After(now) {
		p.log.Warn("Usenet provider taken out of rotation", "provider", pr.id, "for", d, "error", err)
	}
	pr.downUntil = now.Add(d)
	return true
}

// markOK notes a provider that answered (an article or a miss).
func (p *pool) markOK(pr *provider) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !pr.downUntil.IsZero() {
		p.log.Info("Usenet provider back in rotation", "provider", pr.id)
	}
	pr.failStreak = 0
	pr.downUntil = time.Time{}
}

// providerUnusable reports failures that say the provider cannot serve
// anything right now: a refused connection or login, a full account
// (502/400), or v5 having dropped the provider after a 502.
func providerUnusable(err error) bool {
	if errors.Is(err, nntp.ErrMaxConnections) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"nntp auth:", "nntp greeting:", "no main providers"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
