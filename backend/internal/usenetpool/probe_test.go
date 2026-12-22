package usenetpool

import (
	"context"
	"errors"
	"testing"

	nntp "github.com/javi11/nntppool/v5"
)

// A primary that is down is skipped while a backup can serve. If the backup
// misses, the article is not found for playback, but a health
// probe must not call it missing: the provider that was skipped may have it.
func TestProbeWithAProviderDownIsUndecided(t *testing.T) {
	a, b := &fakeClient{fetch: deliver("x")}, &fakeClient{fetch: missing}
	bk := prov("b", 1)
	bk.IsBackupProvider = true
	p := newTestPool(t, []ProviderConfig{prov("a", 1), bk}, []*fakeClient{a, b})
	p.mu.Lock()
	p.providers[0].failStreak = failuresBeforeDown
	p.providers[0].downUntil = nowFunc().Add(minDownTime)
	p.mu.Unlock()

	if _, err := p.Body(context.Background(), "id", nil, nil); !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Body err = %v, want not found among the providers asked", err)
	} else if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Body err = %v, want it to say that a provider was not asked", err)
	}
	_, err := p.Probe(context.Background(), "id")
	if err == nil || errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Probe err = %v, want undecided: provider a was not asked", err)
	}
	if a.callCount() != 0 {
		t.Fatal("the down provider was asked although another one could serve")
	}
}

// A provider that goes down during the request leaves the probe open too.
func TestProbeWithAProviderFailingIsUndecided(t *testing.T) {
	refused := func(context.Context, nntp.Req) (*nntp.ArticleBody, error) {
		return nil, nntp.ErrMaxConnections
	}
	a, b := &fakeClient{fetch: refused}, &fakeClient{fetch: missing}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	_, err := p.Probe(context.Background(), "id")
	if err == nil || errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Probe err = %v, want undecided", err)
	}
}

func TestProbeMissingEverywhereIsNotFound(t *testing.T) {
	a, b := &fakeClient{fetch: missing}, &fakeClient{fetch: missing}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	if _, err := p.Probe(context.Background(), "id"); !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Probe err = %v, want not found", err)
	} else if errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Probe err = %v, but every provider answered", err)
	}
}

// Headers seen on an attempt that failed over belong to that attempt only.
func TestProbeDropsHeadersOfAFailedAttempt(t *testing.T) {
	broken := func(_ context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		if r.OnMeta != nil {
			r.OnMeta(nntp.YEncMeta{FileName: "wrong.mkv", FileSize: 9, PartSize: 9})
		}
		return nil, nntp.ErrConnectionDied
	}
	a, b := &fakeClient{fetch: broken}, &fakeClient{fetch: deliver("x")}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{a, b})

	res, err := p.Probe(context.Background(), "id")
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if res.HasHeaders {
		t.Fatalf("headers %+v came from the attempt that failed", res.Headers)
	}
}
