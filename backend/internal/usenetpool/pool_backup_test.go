package usenetpool

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	nntp "github.com/javi11/nntppool/v5"
)

type fetchFunc = func(context.Context, nntp.Req) (*nntp.ArticleBody, error)

// after answers like next once d has passed.
func after(d time.Duration, next fetchFunc) fetchFunc {
	return func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		select {
		case <-time.After(d):
			return next(ctx, r)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func olderThan(d time.Duration) func(time.Time) bool {
	return func(sent time.Time) bool { return time.Since(sent) >= d }
}

func fetchWithBackup(t *testing.T, p *pool, due time.Duration) (string, BodyResult, time.Duration, error) {
	t.Helper()
	var buf bytes.Buffer
	start := time.Now()
	res, err := p.BodyWithBackup(context.Background(), "x", &buf, olderThan(due))
	if res.N != int64(buf.Len()) {
		t.Fatalf("reported %d bytes, wrote %d", res.N, buf.Len())
	}
	return buf.String(), res, time.Since(start), err
}

func TestBackupRequestCoversASilentProvider(t *testing.T) {
	slow := &fakeClient{fetch: after(time.Minute, deliver("slow"))}
	fast := &fakeClient{fetch: deliver("fast")}
	p := newTestPool(t, []ProviderConfig{prov("a", 2), prov("b", 2)}, []*fakeClient{slow, fast})
	got, res, took, err := fetchWithBackup(t, p, 200*time.Millisecond)
	if err != nil || got != "fast" || !res.Asked || !res.BackupWon || took > time.Second {
		t.Fatalf("%q, %+v, %v after %v", got, res, err, took)
	}
}

func TestNoBackupRequestWhenTheFirstAnswersInTime(t *testing.T) {
	first := &fakeClient{fetch: after(60*time.Millisecond, deliver("first"))}
	other := &fakeClient{fetch: deliver("other")}
	p := newTestPool(t, []ProviderConfig{prov("a", 2), prov("b", 2)}, []*fakeClient{first, other})
	got, res, _, err := fetchWithBackup(t, p, 2*time.Second)
	if err != nil || got != "first" || res.Asked || other.callCount() != 0 {
		t.Fatalf("%q, %+v, %v; other asked %d times", got, res, err, other.callCount())
	}
}

// The first request is not given up at firstByteTimeout: here the other
// provider does not have the article.
func TestSlowFirstRequestIsKeptWhileTheBackupMisses(t *testing.T) {
	slow := &fakeClient{fetch: after(firstByteTimeout+300*time.Millisecond, deliver("late"))}
	calls := 0
	slowThenHang := slow.fetch
	slow.fetch = func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		calls++
		if calls > 1 { // the backup, asking here after its miss
			return after(time.Minute, deliver("never"))(ctx, r)
		}
		return slowThenHang(ctx, r)
	}
	other := &fakeClient{fetch: missing}
	p := newTestPool(t, []ProviderConfig{prov("a", 1), prov("b", 1)}, []*fakeClient{slow, other})
	got, res, _, err := fetchWithBackup(t, p, 100*time.Millisecond)
	if err != nil || got != "late" || !res.Asked || res.BackupWon {
		t.Fatalf("%q, %+v, %v", got, res, err)
	}
}

// With one provider the article is asked for there again.
func TestBackupRequestOnTheOnlyProvider(t *testing.T) {
	only := &fakeClient{}
	first := make(chan struct{}, 1)
	first <- struct{}{}
	only.fetch = func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		select {
		case <-first:
			return after(time.Minute, deliver("stuck"))(ctx, r)
		default:
			return deliver("again")(ctx, r)
		}
	}
	p := newTestPool(t, []ProviderConfig{prov("a", 2)}, []*fakeClient{only})
	got, res, _, err := fetchWithBackup(t, p, 100*time.Millisecond)
	if err != nil || got != "again" || !res.BackupWon {
		t.Fatalf("%q, %+v, %v", got, res, err)
	}
}

func TestBackupRequestReportsAMissAtOnce(t *testing.T) {
	a := &fakeClient{fetch: missing}
	b := &fakeClient{fetch: missing}
	p := newTestPool(t, []ProviderConfig{prov("a", 2), prov("b", 2)}, []*fakeClient{a, b})
	_, res, took, err := fetchWithBackup(t, p, 100*time.Millisecond)
	if !errors.Is(err, ErrArticleNotFoundInProviders) || errors.Is(err, ErrProviderUnavailable) || res.N != 0 || took > time.Second {
		t.Fatalf("%+v, %v after %v", res, err, took)
	}
}

func TestBackupRequestEndsWithItsCaller(t *testing.T) {
	hang := after(time.Minute, deliver("never"))
	p := newTestPool(t, []ProviderConfig{prov("a", 2), prov("b", 2)}, []*fakeClient{{fetch: hang}, {fetch: hang}})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.BodyWithBackup(ctx, "x", &bytes.Buffer{}, olderThan(100*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("%v after %v", err, time.Since(start))
	}
}
