package nntppool

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/puddle/v2"
)

func testProviderPool(t *testing.T, host string, max int, backup bool) *providerPool {
	t.Helper()
	p, err := puddle.NewPool(&puddle.Config[*internalConnection]{
		Constructor: func(context.Context) (*internalConnection, error) { return &internalConnection{}, nil },
		Destructor:  func(*internalConnection) {},
		MaxSize:     int32(max),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return &providerPool{connectionPool: p, provider: UsenetProviderConfig{Host: host, MaxConnections: max, IsBackupProvider: backup}}
}

func hosts(pps []*providerPool) []string {
	out := make([]string, len(pps))
	for i, pp := range pps {
		out[i] = pp.provider.Host
	}
	return out
}

func TestParseLoadMode(t *testing.T) {
	for in, want := range map[string]LoadMode{"balanced": LoadModeBalanced, " Balanced ": LoadModeBalanced, "fill": LoadModeFill, "": LoadModeFill, "junk": LoadModeFill} {
		if got := ParseLoadMode(in); got != want {
			t.Errorf("ParseLoadMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOrderProvidersFillKeepsListOrder(t *testing.T) {
	p := &connectionPool{}
	cp := []*providerPool{testProviderPool(t, "a", 2, false), testProviderPool(t, "b", 2, true), testProviderPool(t, "c", 2, false)}
	if got := hosts(p.orderProviders(cp)); got[0] != "a" || got[1] != "b" || got[2] != "c" {
		t.Fatalf("fill order changed: %v", got)
	}
}

func TestOrderProvidersBalancedPrefersFastAndPutsBackupsLast(t *testing.T) {
	p := &connectionPool{}
	p.SetLoadMode(LoadModeBalanced)
	slow, fast, backup := testProviderPool(t, "slow", 4, false), testProviderPool(t, "fast", 4, false), testProviderPool(t, "backup", 4, true)
	p.recordSpeed(slow.provider.ID(), 1<<20, 300*time.Millisecond)
	p.recordSpeed(fast.provider.ID(), 1<<20, 50*time.Millisecond)
	for range 4 {
		got := hosts(p.orderProviders([]*providerPool{backup, slow, fast}))
		if got[0] != "fast" || got[2] != "backup" {
			t.Fatalf("balanced order = %v", got)
		}
	}
}

func TestRecordSpeedIgnoresSmallBodies(t *testing.T) {
	p := &connectionPool{}
	p.recordSpeed("x", 1024, time.Second)
	if p.msPerMB("x") != 0 {
		t.Fatal("small body was measured")
	}
	p.recordSpeed("x", 1<<20, 100*time.Millisecond)
	if v := p.msPerMB("x"); v < 99 || v > 101 {
		t.Fatalf("msPerMB = %v", v)
	}
}

func TestAcquireOrderedTakesFirstFreedWhenAllFull(t *testing.T) {
	a, b := testProviderPool(t, "a", 1, false), testProviderPool(t, "b", 1, false)
	ctx := context.Background()
	ra, _ := a.connectionPool.Acquire(ctx)
	rb, _ := b.connectionPool.Acquire(ctx)
	defer ra.Release()
	go func() { time.Sleep(20 * time.Millisecond); rb.Release() }()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	res, err := acquireOrdered(ctx, []*providerPool{a, b})
	if err != nil {
		t.Fatal(err)
	}
	res.Release()
}
