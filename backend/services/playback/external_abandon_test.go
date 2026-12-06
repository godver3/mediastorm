package playback

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"novastream/config"
)

func newAbandonTestService(t *testing.T) (*Service, chan string) {
	t.Helper()
	deletes := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("mode") == "queue" && r.URL.Query().Get("name") == "delete" {
			deletes <- r.URL.Query().Get("value")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":true}`))
	}))
	t.Cleanup(server.Close)

	svc := NewService(config.NewManager(filepath.Join(t.TempDir(), "settings.json")), nil, nil)
	svc.externalJobs[7] = &externalUsenetJob{
		ID:          7,
		EngineJobID: "ms_job7",
		ReuseKey:    "key7",
		Waiters:     1,
		Engine: config.UsenetEngineSettings{
			Name:    "Oracle Engine",
			Type:    "mediastorm",
			BaseURL: server.URL,
			APIPath: "/internal/usenet-engine/api",
		},
	}
	svc.externalByKey["key7"] = 7
	return svc, deletes
}

func TestAbandonQueuedJobCancelsEngineJobWhenLastWaiterLeaves(t *testing.T) {
	svc, deletes := newAbandonTestService(t)

	svc.AbandonQueuedJob(7)

	select {
	case id := <-deletes:
		if id != "ms_job7" {
			t.Fatalf("engine delete value = %q, want ms_job7", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("engine delete was not sent")
	}
	svc.externalMu.Lock()
	defer svc.externalMu.Unlock()
	if svc.externalJobs[7] != nil {
		t.Fatal("abandoned job still tracked")
	}
	if _, ok := svc.externalByKey["key7"]; ok {
		t.Fatal("abandoned job still reusable by key")
	}
}

func TestAbandonQueuedJobKeepsSharedJobForRemainingWaiter(t *testing.T) {
	svc, deletes := newAbandonTestService(t)
	svc.externalJobs[7].Waiters = 2 // submitter + one reuse

	svc.AbandonQueuedJob(7)

	select {
	case id := <-deletes:
		t.Fatalf("engine delete sent for %q while a waiter remains", id)
	case <-time.After(200 * time.Millisecond):
	}
	if svc.externalJobs[7] == nil || svc.externalJobs[7].Waiters != 1 {
		t.Fatal("shared job should stay tracked with one waiter")
	}
}

func TestAbandonQueuedJobUnknownIDIsNoop(t *testing.T) {
	svc, deletes := newAbandonTestService(t)
	svc.AbandonQueuedJob(99)
	select {
	case id := <-deletes:
		t.Fatalf("unexpected engine delete %q", id)
	case <-time.After(100 * time.Millisecond):
	}
}
