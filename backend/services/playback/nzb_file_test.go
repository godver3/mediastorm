package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"novastream/config"
	"novastream/models"
)

// TestResolveNZBFileWaitsForExternalEngine: an NZB file goes to the external
// engine without any indexer, and the resolve returns once it is done.
func TestResolveNZBFileWaitsForExternalEngine(t *testing.T) {
	old := usenetBatchPollInterval
	usenetBatchPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { usenetBatchPollInterval = old })

	var submitted atomic.Int32
	var stuck atomic.Bool
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/webdav/") { // where the engine puts what it finished
			if submitted.Load() == 0 || stuck.Load() || r.URL.Path != "/webdav/movies/Movie.2024/Movie.2024.mkv" {
				http.NotFound(w, r)
			}
			return
		}
		answer := map[string]any{"status": true}
		switch r.URL.Query().Get("mode") {
		case "addfile":
			_, header, err := r.FormFile("nzbfile")
			if err != nil || !stuck.Load() && header.Filename != "Movie.2024.nzb" {
				t.Errorf("submitted %v, %v", header, err)
			}
			submitted.Add(1)
			answer["nzo_ids"] = []string{"job"}
		case "queue":
			answer["queue"] = map[string]any{"slots": []map[string]any{}}
		case "history":
			slots := []map[string]any{}
			if submitted.Load() > 0 && !stuck.Load() {
				slots = append(slots, map[string]any{"nzo_id": "job", "status": "Completed", "nzb_name": "Movie.2024.nzb", "bytes": 10, "storage": "/mnt/dav/movies/Movie.2024/Movie.2024.mkv"})
			}
			answer["history"] = map[string]any{"slots": slots}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer engine.Close()

	settings := config.DefaultSettings()
	settings.UsenetEngines = []config.UsenetEngineSettings{{Name: "Engine", Type: "nzbdav", Enabled: true, BaseURL: engine.URL,
		WebDAVBaseURL: engine.URL + "/webdav", Config: map[string]string{"webdavPathPrefix": "/mnt/dav"}}}
	cfg := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	if err := cfg.Save(settings); err != nil {
		t.Fatal(err)
	}
	nzb := []byte(`<?xml version="1.0"?><nzb><file subject="Movie.mkv"><segments><segment bytes="10">abc</segment></segments></file></nzb>`)
	candidate := models.NZBResult{Title: "Movie.2024", ServiceType: models.ServiceTypeUsenet}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	svc := NewService(cfg, nil, nil)
	for i := 0; i < 2; i++ { // the second time from the finished job
		res, err := svc.ResolveNZBFile(ctx, candidate, "Movie.2024.nzb", nzb)
		if err != nil || res.WebDAVPath != engine.URL+"/webdav/movies/Movie.2024/Movie.2024.mkv" {
			t.Fatalf("resolve %d: %+v, %v", i, res, err)
		}
	}
	if submitted.Load() != 1 {
		t.Errorf("submitted %d times, want once", submitted.Load())
	}

	// Giving up on a release that never finishes frees its job.
	stuck.Store(true)
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if res, err := svc.ResolveNZBFile(short, candidate, "Other.2024.nzb", bytes.ReplaceAll(nzb, []byte("abc"), []byte("def"))); err == nil {
		t.Fatalf("stuck release resolved: %+v", res)
	}
	svc.externalMu.Lock()
	defer svc.externalMu.Unlock()
	if len(svc.externalJobs) != 0 {
		t.Errorf("%d jobs still tracked", len(svc.externalJobs))
	}
}
