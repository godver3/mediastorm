package debrid

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"
)

// Real-Debrid accepts a burst of concurrent addMagnet calls but answers them
// slowly: with the prequeue's 8-wide candidate race every call outlived the
// resolution API timeout, the first timeout opened the circuit, and every
// remaining candidate then failed instantly. Torbox handles the same burst
// fine. Mutating calls are therefore capped per provider; the wait for a slot
// happens before the per-call API timeout starts, so queueing is not mistaken
// for a provider outage.
// Real-Debrid also answers bursts with 429 too_many_requests, so its adds run
// one at a time.
var providerAddConcurrency = map[string]int{
	"realdebrid": 1,
}

// RateLimitWaiter is implemented by clients that track a provider-requested
// slowdown. The circuit waits on it before the per-call API timeout starts.
type RateLimitWaiter interface {
	WaitForRateLimit(ctx context.Context) error
}

type providerSlots struct {
	mu    sync.Mutex
	slots map[string]chan struct{}
}

// acquireAddSlot takes a provider add slot and waits out any active
// rate-limit slowdown, both against the caller's context.
func (p *resolutionCircuitProvider) acquireAddSlot(ctx context.Context) (func(), error) {
	release, err := p.circuit.addSlots.acquire(ctx, p.Name())
	if err != nil {
		return nil, err
	}
	if waiter, ok := p.Provider.(RateLimitWaiter); ok {
		if err := waiter.WaitForRateLimit(ctx); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

func (s *providerSlots) acquire(ctx context.Context, provider string) (func(), error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	limit := providerAddConcurrency[provider]
	if limit <= 0 {
		return func() {}, nil
	}
	s.mu.Lock()
	if s.slots == nil {
		s.slots = make(map[string]chan struct{})
	}
	ch := s.slots[provider]
	if ch == nil {
		ch = make(chan struct{}, limit)
		s.slots[provider] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TorrentHashFinder is implemented by providers that can look up a torrent
// by info hash. It lets a timed-out add be cleaned up: the provider often
// accepted the magnet even though the response never reached us. Only torrents
// added at or after addedAfter match, so an older copy the user is watching is
// never touched.
type TorrentHashFinder interface {
	FindTorrentIDByHash(ctx context.Context, infoHash string, addedAfter time.Time) (string, error)
}

const orphanReapDelay = 5 * time.Second

// reapTimedOutAdd removes a torrent the provider accepted after our add call
// timed out, so abandoned candidates don't pile up in the user's account.
func reapTimedOutAdd(provider Provider, magnetURL string, startedAt time.Time) {
	finder, ok := provider.(TorrentHashFinder)
	if !ok {
		return
	}
	hash := extractInfoHashFromMagnet(magnetURL)
	if hash == "" {
		return
	}
	go func() {
		time.Sleep(orphanReapDelay)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		id, err := finder.FindTorrentIDByHash(ctx, hash, startedAt)
		if err != nil || id == "" {
			return
		}
		if err := provider.DeleteTorrent(ctx, id); err != nil {
			log.Printf("[debrid-circuit] failed to remove %s torrent %s left by timed-out add: %v", provider.Name(), id, err)
			return
		}
		log.Printf("[debrid-circuit] removed %s torrent %s (hash %s) left by timed-out add", provider.Name(), id, hash)
	}()
}
