package indexerpace

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"novastream/internal/providerbreaker"
)

// turn is when a queued request was let through or refused.
type turn struct {
	name string
	at   time.Duration
	err  error
}

// queue is a pacer with requests that arrive in a known order, in fake time.
type queue struct {
	*pacer
	start time.Time
	turns chan turn
}

func newQueue() *queue {
	return &queue{pacer: newPacer(burst, interval), start: time.Now(), turns: make(chan turn, 100)}
}

func (q *queue) ask(ctx context.Context, name string, kind Kind, maxWait time.Duration) {
	go func() {
		err := q.wait(ctx, kind, maxWait)
		q.turns <- turn{name, time.Since(q.start).Round(time.Second), err}
	}()
	synctest.Wait()
}

func (q *queue) next(t *testing.T, name string, at time.Duration, want error) {
	t.Helper()
	got := <-q.turns
	if got.name != name || got.at != at || !errors.Is(got.err, want) {
		t.Fatalf("turn %q at %s (%v), want %q at %s (%v)", got.name, got.at, got.err, name, at, want)
	}
}

func TestRequestsAreSpacedAfterTheBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue()
		names := []string{"1", "2", "3", "4", "5", "6"}
		for _, name := range names {
			q.ask(t.Context(), name, Search, MaxSearchWait)
		}
		// A seventh would wait 12 s: refused at once instead.
		q.ask(t.Context(), "too many", Search, MaxSearchWait)
		got := []turn{}
		for range 4 {
			got = append(got, <-q.turns)
		}
		for _, name := range names[:3] {
			if !slices.Contains(got, turn{name, 0, nil}) {
				t.Errorf("%s was not let through at once: %v", name, got)
			}
		}
		if !slices.Contains(got, turn{"too many", 0, ErrBusy}) {
			t.Errorf("the seventh was not refused: %v", got)
		}
		q.next(t, "4", 3*time.Second, nil)
		q.next(t, "5", 6*time.Second, nil)
		q.next(t, "6", 9*time.Second, nil)

		// Unused turns add up to a new burst, not to more.
		time.Sleep(time.Hour)
		for range burst {
			if err := q.wait(t.Context(), Search, time.Second); err != nil {
				t.Fatal(err)
			}
		}
		if err := q.wait(t.Context(), Search, time.Second); !errors.Is(err, ErrBusy) {
			t.Fatalf("a fourth request at once: %v", err)
		}
	})
}

func TestDownloadsGoBeforeSearches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue()
		q.tokens = 0
		q.ask(t.Context(), "search 1", Search, MaxSearchWait)
		q.ask(t.Context(), "search 2", Search, MaxSearchWait)
		q.ask(t.Context(), "download 1", Download, MaxDownloadWait)
		q.ask(t.Context(), "download 2", Download, MaxDownloadWait)
		q.next(t, "download 1", 3*time.Second, nil)
		q.next(t, "download 2", 6*time.Second, nil)
		q.next(t, "search 1", 9*time.Second, nil)
		// Pushed back beyond what a search may wait.
		q.next(t, "search 2", 10*time.Second, ErrBusy)
		if len(q.pacer.queue) != 0 {
			t.Error("a refused search is still queued")
		}
	})
}

func TestCancelledRequestGivesUpItsPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue()
		q.tokens = 0
		ctx, cancel := context.WithCancel(t.Context())
		q.ask(ctx, "cancelled", Search, MaxSearchWait)
		q.ask(t.Context(), "next", Search, MaxSearchWait)
		time.Sleep(time.Second)
		cancel()
		q.next(t, "cancelled", time.Second, context.Canceled)
		q.next(t, "next", 3*time.Second, nil)
		if err := q.wait(ctx, Search, MaxSearchWait); !errors.Is(err, context.Canceled) {
			t.Fatalf("wait with an ended context: %v", err)
		}
	})
}

// TestTurnGivenToALeavingRequestIsHandedBack: the turn and the end of the wait
// can come at the same moment.
func TestTurnGivenToALeavingRequestIsHandedBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPacer(burst, interval)
		w := &waiter{done: make(chan error, 1)}
		p.tokens = 0
		w.done <- nil
		if err := p.leave(w, context.Canceled); !errors.Is(err, context.Canceled) || p.tokens != 1 {
			t.Fatalf("leave: %v, %v turns left", err, p.tokens)
		}
	})
}

func TestBlockDropsWaitingRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQueue()
		q.tokens = 0
		q.ask(t.Context(), "waiting", Download, MaxDownloadWait)
		q.block(time.Now().Add(30 * time.Minute))
		q.block(time.Now().Add(time.Minute)) // a shorter one changes nothing
		if got := <-q.turns; got.at != 0 || got.err == nil || errors.Is(got.err, ErrBusy) {
			t.Fatalf("waiting request: %+v", got)
		}
		time.Sleep(29 * time.Minute)
		if err := q.wait(t.Context(), Download, MaxDownloadWait); err == nil {
			t.Fatal("sent during the block")
		}
		time.Sleep(time.Minute)
		if err := q.wait(t.Context(), Download, MaxDownloadWait); err != nil {
			t.Fatalf("after the block: %v", err)
		}
	})
}

func TestOnlyNZBgeekIsPaced(t *testing.T) {
	for host, want := range map[string]bool{
		"nzbgeek.info": true, "api.nzbgeek.info": true, "API.NZBgeek.info.": true,
		"": false, "notnzbgeek.info": false, "nzbgeek.info.example": false, "localhost": false,
	} {
		if Paced(host) != want {
			t.Errorf("Paced(%q) = %v", host, !want)
		}
	}
	for range 50 {
		if err := Wait(t.Context(), "indexer.example", Search); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecordRateLimit(t *testing.T) {
	t.Cleanup(Reset)
	for name, tc := range map[string]struct {
		host, retryAfter string
		want             []time.Duration // the pause after each block in a row
		blocked          bool
	}{
		"NZBgeek's own time":  {"api.nzbgeek.info", "1800", []time.Duration{30 * time.Minute, 30 * time.Minute, 30 * time.Minute}, true},
		"NZBgeek, no time":    {"api.nzbgeek.info", "", []time.Duration{time.Hour, 2 * time.Hour}, false},
		"NZBgeek, short time": {"api.nzbgeek.info", "5", []time.Duration{time.Hour, 2 * time.Hour}, false},
		"other indexer":       {"indexer.example", "1800", []time.Duration{time.Hour, 2 * time.Hour}, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				Reset()
				breaker := providerbreaker.New()
				header := http.Header{}
				if tc.retryAfter != "" {
					header.Set("Retry-After", tc.retryAfter)
				}
				for _, want := range tc.want {
					until := RecordRateLimit(breaker, "Indexer", tc.host, header)
					if got := time.Until(until); got != want {
						t.Fatalf("pause %s, want %s", got, want)
					}
					if err := Wait(t.Context(), tc.host, Download); (err != nil) != tc.blocked {
						t.Fatalf("request during the pause: %v", err)
					}
					time.Sleep(want)
				}
			})
		})
	}
}
