package debrid

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type slowAddProvider struct {
	circuitTestProvider
	name     string
	inFlight atomic.Int32
	peak     atomic.Int32
	hold     time.Duration
}

func (p *slowAddProvider) Name() string { return p.name }

func (p *slowAddProvider) AddMagnet(ctx context.Context, _ string) (*AddMagnetResult, error) {
	n := p.inFlight.Add(1)
	defer p.inFlight.Add(-1)
	for {
		peak := p.peak.Load()
		if n <= peak || p.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	select {
	case <-time.After(p.hold):
		return &AddMagnetResult{ID: "1"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestResolutionCircuitCapsRealDebridAddConcurrency(t *testing.T) {
	circuit := newProviderResolutionCircuit()
	// Queueing for a slot must not eat into the per-call API timeout.
	circuit.apiTimeout = 200 * time.Millisecond
	provider := &slowAddProvider{name: "realdebrid", hold: 100 * time.Millisecond}
	wrapped := circuit.wrap(provider)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := wrapped.AddMagnet(context.Background(), "magnet:?xt=urn:btih:abc")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("queued add failed: %v", err)
		}
	}
	if got, want := provider.peak.Load(), int32(providerAddConcurrency["realdebrid"]); got != want {
		t.Fatalf("peak concurrent adds = %d, want %d", got, want)
	}
}

func TestResolutionCircuitLeavesOtherProvidersUncapped(t *testing.T) {
	circuit := newProviderResolutionCircuit()
	provider := &slowAddProvider{name: "torbox", hold: 50 * time.Millisecond}
	wrapped := circuit.wrap(provider)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = wrapped.AddMagnet(context.Background(), "")
		}()
	}
	wg.Wait()
	if provider.peak.Load() < 6 {
		t.Fatalf("torbox adds were throttled: peak %d", provider.peak.Load())
	}
}

func TestResolutionCircuitReapsTimedOutAdd(t *testing.T) {
	circuit := newProviderResolutionCircuit()
	circuit.apiTimeout = 20 * time.Millisecond
	reaped := make(chan string, 1)
	circuit.reapOrphans = func(_ Provider, magnetURL string, _ time.Time) { reaped <- magnetURL }
	provider := &slowAddProvider{name: "realdebrid", hold: time.Second}

	if _, err := circuit.wrap(provider).AddMagnet(context.Background(), "magnet:?xt=urn:btih:ABC"); err == nil {
		t.Fatal("expected timeout")
	}
	select {
	case got := <-reaped:
		if got != "magnet:?xt=urn:btih:ABC" {
			t.Fatalf("reaped %q", got)
		}
	default:
		t.Fatal("timed-out add was not reaped")
	}
}

func TestResolutionCircuitDoesNotReapSuccessfulAdd(t *testing.T) {
	circuit := newProviderResolutionCircuit()
	circuit.reapOrphans = func(Provider, string, time.Time) { t.Fatal("successful add must not be reaped") }
	if _, err := circuit.wrap(&slowAddProvider{name: "realdebrid"}).AddMagnet(context.Background(), "magnet:?xt=urn:btih:abc"); err != nil {
		t.Fatal(err)
	}
}

func TestResolutionCircuitIgnoresRateLimitPacing(t *testing.T) {
	circuit := newProviderResolutionCircuit()
	provider := &circuitTestProvider{err: fmt.Errorf("%w: retry in 4s", ErrProviderRateLimited)}
	wrapped := circuit.wrap(provider)
	for i := 0; i < 3; i++ {
		if _, err := wrapped.AddMagnet(context.Background(), ""); !errors.Is(err, ErrProviderRateLimited) {
			t.Fatalf("call %d: got %v, want rate-limited error", i, err)
		}
	}
	if got := provider.callCount(); got != 3 {
		t.Fatalf("circuit opened on rate-limit pacing: provider saw %d calls, want 3", got)
	}
}

func TestResolutionCircuitStillDeletesWhileOpen(t *testing.T) {
	circuit := newProviderResolutionCircuit()
	circuit.apiTimeout = 10 * time.Millisecond
	provider := &circuitTestProvider{wait: true}
	wrapped := circuit.wrap(provider)
	if _, err := wrapped.AddMagnet(context.Background(), ""); err == nil {
		t.Fatal("expected add timeout to open the circuit")
	}
	provider.mu.Lock()
	provider.wait = false
	provider.mu.Unlock()
	if _, err := wrapped.AddMagnet(context.Background(), ""); err == nil {
		t.Fatal("expected open circuit to refuse adds")
	}
	if err := wrapped.DeleteTorrent(context.Background(), "1"); err != nil {
		t.Fatalf("cleanup delete refused by open circuit: %v", err)
	}
}
