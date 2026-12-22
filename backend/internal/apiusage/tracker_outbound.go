package apiusage

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"novastream/internal/requestsecurity"
	"novastream/internal/urlredact"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (t *Tracker) loadOutboundEvents(now time.Time) error {
	t.mu.RLock()
	storageDir := t.storageDir
	t.mu.RUnlock()
	if storageDir == "" {
		return nil
	}

	entries, err := os.ReadDir(storageDir)
	if err != nil {
		return err
	}
	cutoff := now.Add(-outboundRetention)
	windowCutoff := now.Add(-outboundWindowRetention)
	loadedOutbound := make(map[string]OutboundUsage)
	loadedEvents := make([]outboundEvent, 0)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "outbound-") || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		path := filepath.Join(storageDir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var event outboundEvent
			if err := json.Unmarshal([]byte(line), &event); err != nil || event.At.Before(cutoff) {
				continue
			}
			recordLoadedOutboundUsage(loadedOutbound, event)
			if !event.At.Before(windowCutoff) {
				loadedEvents = append(loadedEvents, event)
			}
		}
	}
	sort.Slice(loadedEvents, func(i, j int) bool {
		return loadedEvents[i].At.Before(loadedEvents[j].At)
	})

	t.mu.Lock()
	t.outbound = loadedOutbound
	t.outboundEvents = loadedEvents
	t.mu.Unlock()
	return nil
}

func recordLoadedOutboundUsage(outbound map[string]OutboundUsage, event outboundEvent) {
	entry := outbound[event.Key]
	entry.Key = event.Key
	entry.Provider = event.Provider
	entry.Operation = event.Operation
	entry.Method = event.Method
	entry.Host = event.Host
	entry.Count++
	if event.Status > 0 && event.Status < 400 {
		entry.SuccessCount++
	} else {
		entry.FailureCount++
	}
	entry.TotalDurationMS += event.DurationMS
	if entry.LastCalledAt.IsZero() || !event.At.Before(entry.LastCalledAt) {
		entry.LastPath = event.Path
		entry.LastStatus = event.Status
		entry.LastDurationMS = event.DurationMS
		entry.LastCalledAt = event.At
	}
	outbound[event.Key] = entry
}

func appendOutboundEvent(storageDir string, event outboundEvent) error {
	if err := os.MkdirAll(storageDir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(storageDir, "outbound-"+event.At.Format("2006-01-02")+".jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		return err
	}
	return nil
}

func (t *Tracker) pruneOutboundFiles(now time.Time) error {
	t.mu.RLock()
	storageDir := t.storageDir
	t.mu.RUnlock()
	if storageDir == "" {
		return nil
	}

	entries, err := os.ReadDir(storageDir)
	if err != nil {
		return err
	}
	cutoffDay := now.Add(-outboundRetention).Format("2006-01-02")
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "outbound-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		day := strings.TrimSuffix(strings.TrimPrefix(name, "outbound-"), ".jsonl")
		if day < cutoffDay {
			_ = os.Remove(filepath.Join(storageDir, name))
		}
	}
	return nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func Do(client *http.Client, provider, operation string, req *http.Request) (*http.Response, error) {
	if client == nil {
		client = http.DefaultClient
	}
	startedAt := time.Now()
	resp, err := client.Do(req)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	rawURL := ""
	method := ""
	if req != nil {
		method = req.Method
		if req.URL != nil {
			rawURL = req.URL.String()
		}
	}
	GetTracker().RecordOutbound(provider, operation, method, rawURL, status, time.Since(startedAt))
	return resp, redactRequestError(err)
}

// redactRequestError keeps credentials in the request URL out of the error.
// net/http repeats the full URL in its errors, and Stremio addons carry their
// config or auth token in the path, so only the scheme and host are kept. The
// cause stays wrapped, so errors.Is/As and timeout checks still work.
func redactRequestError(err error) error {
	var requestErr *url.Error
	if !errors.As(err, &requestErr) {
		return urlredact.Error(err)
	}
	redacted := *requestErr
	redacted.URL = requestsecurity.URLForLog(requestErr.URL)
	redacted.Err = urlredact.Error(requestErr.Err)
	if redacted.Err != nil {
		// A bad redirect quotes its target, which can repeat the same path.
		if msg := redacted.Err.Error(); requestsecurity.TextForLog(msg) != msg {
			redacted.Err = errors.New(requestsecurity.TextForLog(msg))
		}
	}
	return &redacted
}

func (w *statusRecorder) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func Track(key, label, group string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		startedAt := time.Now()
		recorder := &statusRecorder{ResponseWriter: w}
		defer func() {
			GetTracker().Record(key, label, group, r.Method, r.URL.Path, recorder.status, time.Since(startedAt))
		}()
		next.ServeHTTP(recorder, r)
	}
}
