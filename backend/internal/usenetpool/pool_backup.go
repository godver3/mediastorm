package usenetpool

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// BackupFetcher is implemented by pools that can ask for an article a second
// time while the first request is still waiting.
type BackupFetcher interface {
	// BodyWithBackup is Pool.Body for an article someone may be waiting for.
	// While nothing has arrived, due is asked every backupCheckInterval, with
	// the time the request was handed to a provider; once it says yes the
	// article is requested again, on another provider where one has a free
	// connection. The first request with data delivers the article and the
	// other one is dropped. Until then the first is kept: a provider that is
	// slow to start usually does answer within a few seconds.
	BodyWithBackup(ctx context.Context, msgID string, w io.Writer, due func(sent time.Time) bool) (BodyResult, error)
}

// BodyResult says how an article was fetched.
type BodyResult struct {
	N         int64 // bytes that reached the writer
	Asked     bool  // a backup request was sent
	BackupWon bool  // and it delivered the article
}

const backupCheckInterval = 50 * time.Millisecond

var errOtherRequestDelivers = errors.New("usenetpool: the other request delivers this article")

// backupPair is what the two requests for one article share.
type backupPair struct {
	mu     sync.Mutex
	w      io.Writer
	winner *backupLeg
	first  atomic.Pointer[provider] // what the first request is waiting on
	sentAt atomic.Int64
}

// backupLeg is one of the two requests, and the writer it fetches into.
type backupLeg struct {
	pair   *backupPair
	other  *backupLeg
	cancel context.CancelFunc
	backup bool
}

func (l *backupLeg) Write(b []byte) (int, error) {
	p := l.pair
	p.mu.Lock()
	if p.winner == nil {
		p.winner = l
		l.other.cancel()
	}
	won := p.winner == l
	p.mu.Unlock()
	if !won {
		return 0, errOtherRequestDelivers
	}
	return p.w.Write(b)
}

func (p *backupPair) won() *backupLeg {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.winner
}

// BodyWithBackup implements BackupFetcher.
func (p *pool) BodyWithBackup(ctx context.Context, msgID string, w io.Writer, due func(sent time.Time) bool) (BodyResult, error) {
	pair := &backupPair{w: w}
	ctx1, cancel1 := context.WithCancel(ctx)
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(ctx)
	defer cancel2()
	first := &backupLeg{pair: pair, cancel: cancel1}
	second := &backupLeg{pair: pair, cancel: cancel2, backup: true}
	first.other, second.other = second, first

	type outcome struct {
		leg *backupLeg
		n   int64
		err error
	}
	results := make(chan outcome, 2)
	run := func(ctx context.Context, leg *backupLeg) {
		n, err := p.body(ctx, msgID, leg, &fetchHooks{leg: leg})
		results <- outcome{leg, n, err}
	}
	go run(ctx1, first)
	running := 1
	var res BodyResult
	var failed error

	tick := time.NewTicker(backupCheckInterval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			sent := pair.sentAt.Load()
			if !res.Asked && sent != 0 && pair.won() == nil && due(time.Unix(0, sent)) {
				res.Asked = true
				running++
				go run(ctx2, second)
			}
		case r := <-results:
			running--
			won := pair.won()
			if won != nil && won != r.leg {
				continue // the dropped one; the winner is still delivering
			}
			if won == r.leg || r.err == nil || everyProviderMissed(r.err) {
				res.N, res.BackupWon = r.n, r.leg.backup && r.err == nil
				return res, r.err
			}
			// It failed without data; the other one may still deliver. A
			// failure outweighs a miss: the article may exist.
			if failed == nil || errors.Is(failed, ErrArticleNotFoundInProviders) {
				failed = r.err
			}
			if running == 0 {
				return res, failed
			}
		}
	}
}

// everyProviderMissed reports an answer that asking again cannot change.
func everyProviderMissed(err error) bool {
	return errors.Is(err, ErrArticleNotFoundInProviders) && !errors.Is(err, ErrProviderUnavailable)
}

// noteAttempt tells the pair which provider its first request is waiting on.
func (h *fetchHooks) noteAttempt(pr *provider) {
	if h == nil || h.leg == nil || h.leg.backup {
		return
	}
	h.leg.pair.first.Store(pr)
	h.leg.pair.sentAt.Store(time.Now().UnixNano())
}

// patient reports a request that is kept waiting past firstByteTimeout: the
// first of a pair, which the second covers.
func (h *fetchHooks) patient() bool { return h != nil && h.leg != nil && !h.leg.backup }

// avoid is the provider a backup request asks last, nil for any other request.
func (h *fetchHooks) avoid() *provider {
	if h == nil || h.leg == nil || !h.leg.backup {
		return nil
	}
	return h.leg.pair.first.Load()
}

// putLast moves pr to the end of the candidates.
func putLast(in []*provider, pr *provider) []*provider {
	if pr == nil {
		return in
	}
	out := make([]*provider, 0, len(in))
	for _, other := range in {
		if other != pr {
			out = append(out, other)
		}
	}
	if len(out) < len(in) {
		out = append(out, pr)
	}
	return out
}
