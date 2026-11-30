package handlers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"novastream/internal/torboxrate"
	"novastream/services/streaming"
)

type thumbnailStreamFunc func(context.Context, streaming.Request) (*streaming.Response, error)

func (f thumbnailStreamFunc) Stream(ctx context.Context, req streaming.Request) (*streaming.Response, error) {
	return f(ctx, req)
}

type thumbnailRoundTripFunc func(*http.Request) (*http.Response, error)

func (f thumbnailRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestThumbnailSourceBridgeForwardsRangeAndStoredAuth(t *testing.T) {
	key := strings.Repeat("a", 24)
	bridge := &thumbnailSourceBridge{
		secret: "test-secret",
		sessions: map[string]thumbnailSourceSession{
			key: {sourceURL: "https://media.example/movie.mkv", authHeader: "Authorization: Basic stored\r\n"},
		},
	}
	bridge.client = &http.Client{Transport: thumbnailRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if got := request.Header.Get("Range"); got != "bytes=100-199" {
			t.Fatalf("upstream Range = %q", got)
		}
		if got := request.Header.Get("Authorization"); got != "Basic stored" {
			t.Fatalf("upstream Authorization = %q", got)
		}
		return &http.Response{
			StatusCode: http.StatusPartialContent,
			Header: http.Header{
				"Content-Range":  []string{"bytes 100-102/1000"},
				"Content-Length": []string{"3"},
			},
			Body: io.NopCloser(strings.NewReader("abc")),
		}, nil
	})}

	req := httptest.NewRequest(http.MethodGet, "/thumbnail-source/test-secret/"+key, nil)
	req.Header.Set("Range", "bytes=100-199")
	req.Header.Set("Authorization", "Bearer client-must-not-pass-through")
	rec := httptest.NewRecorder()
	bridge.serveHTTP(rec, req)

	if rec.Code != http.StatusPartialContent || rec.Body.String() != "abc" {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 100-102/1000" {
		t.Fatalf("response Content-Range = %q", got)
	}
}

func TestThumbnailRedirectPolicyPreservesAuthOnlyWithinOrigin(t *testing.T) {
	original := &http.Request{
		URL:    &url.URL{Scheme: "https", Host: "webdav.example", Path: "/movie.mkv"},
		Header: http.Header{"Authorization": []string{"Basic stored"}},
	}

	sameOrigin := &http.Request{
		URL:    &url.URL{Scheme: "https", Host: "webdav.example", Path: "/redirected/movie.mkv"},
		Header: make(http.Header),
	}
	if err := thumbnailRedirectPolicy(sameOrigin, []*http.Request{original}); err != nil {
		t.Fatalf("same-origin redirect policy: %v", err)
	}
	if got := sameOrigin.Header.Get("Authorization"); got != "Basic stored" {
		t.Fatalf("same-origin Authorization = %q", got)
	}

	crossOrigin := &http.Request{
		URL:    &url.URL{Scheme: "https", Host: "cdn.example", Path: "/movie.mkv"},
		Header: make(http.Header),
	}
	if err := thumbnailRedirectPolicy(crossOrigin, []*http.Request{original}); err != nil {
		t.Fatalf("cross-origin redirect policy: %v", err)
	}
	if got := crossOrigin.Header.Get("Authorization"); got != "" {
		t.Fatalf("cross-origin Authorization = %q, want empty", got)
	}
}

func TestThumbnailSourceBridgeRetriesTorBox429AfterSharedCooldown(t *testing.T) {
	originalCooldown := torboxrate.Downloads
	torboxrate.Downloads = &torboxrate.Cooldown{}
	defer func() { torboxrate.Downloads = originalCooldown }()

	var hits int64
	bridge := &thumbnailSourceBridge{}
	bridge.client = &http.Client{Transport: thumbnailRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if hit := atomic.AddInt64(&hits, 1); hit == 1 {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Status:     "429 Too Many Requests",
				Header:     http.Header{"Retry-After": []string{"0"}},
				Body:       io.NopCloser(strings.NewReader("Too many requests, retry in 0s")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusPartialContent,
			Status:     "206 Partial Content",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("frame")),
		}, nil
	})}

	response, err := bridge.doRequest(context.Background(), http.MethodGet, thumbnailSourceSession{
		sourceURL: "https://store-073.wnam.tb-cdn.io/movie.mkv",
	}, http.Header{"Range": []string{"bytes=0-9"}})
	if err != nil {
		t.Fatalf("doRequest() error = %v", err)
	}
	defer response.Body.Close()
	if body, readErr := io.ReadAll(response.Body); readErr != nil || string(body) != "frame" {
		t.Fatalf("response body = %q, err=%v; want frame", body, readErr)
	}
	if got := atomic.LoadInt64(&hits); got != 2 {
		t.Fatalf("upstream hits = %d, want 2", got)
	}
}

func TestThumbnailSourceBridgeServesProviderPathsInProcess(t *testing.T) {
	key := strings.Repeat("b", 24)
	var gotReq streaming.Request
	bridge := &thumbnailSourceBridge{
		secret:   "test-secret",
		sessions: map[string]thumbnailSourceSession{key: {sourceURL: "plexmedia:item-1"}},
		client: &http.Client{Transport: thumbnailRoundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatal("provider path must not be fetched over HTTP")
			return nil, nil
		})},
		streamer: thumbnailStreamFunc(func(_ context.Context, req streaming.Request) (*streaming.Response, error) {
			gotReq = req
			return &streaming.Response{
				Body:          io.NopCloser(strings.NewReader("xyz")),
				Headers:       http.Header{"Content-Range": []string{"bytes 10-12/500"}},
				ContentLength: 3,
			}, nil
		}),
	}

	req := httptest.NewRequest(http.MethodGet, "/thumbnail-source/test-secret/"+key, nil)
	req.Header.Set("Range", "bytes=10-12")
	rec := httptest.NewRecorder()
	bridge.serveHTTP(rec, req)

	if gotReq.Path != "plexmedia:item-1" || gotReq.RangeHeader != "bytes=10-12" || gotReq.Method != http.MethodGet {
		t.Fatalf("provider request = %+v", gotReq)
	}
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "xyz" {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Length"); got != "3" {
		t.Fatalf("response Content-Length = %q", got)
	}
}

func TestThumbnailSourceBridgeProviderPathWithoutStreamerFails(t *testing.T) {
	key := strings.Repeat("c", 24)
	bridge := &thumbnailSourceBridge{
		secret:   "test-secret",
		sessions: map[string]thumbnailSourceSession{key: {sourceURL: "jellyfinmedia:item-2"}},
		client:   &http.Client{},
	}
	rec := httptest.NewRecorder()
	bridge.serveHTTP(rec, httptest.NewRequest(http.MethodGet, "/thumbnail-source/test-secret/"+key, nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestThumbnailFrameInputReadsLocalFilesDirectly(t *testing.T) {
	file := filepath.Join(t.TempDir(), "Movie (2020).mkv")
	if err := os.WriteFile(file, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	manager := &ThumbnailManager{baseDir: t.TempDir(), sourceBridge: newThumbnailSourceBridge()}
	input, auth, options := manager.frameInput(strings.Repeat("d", 24), file, "")
	if input != file || auth != "" || len(options) != 0 {
		t.Fatalf("frameInput = %q %q %v, want the file path with no HTTP options", input, auth, options)
	}
}

func TestThumbnailSourceKinds(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rec.ts")
	if err := os.WriteFile(file, []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		source     string
		http, file bool
	}{
		{"https://cdn.example/a.mkv", true, false},
		{"HTTP://host/webdav/a.mkv", true, false},
		{file, false, true},
		{filepath.Dir(file), false, false},
		{"/debrid/torbox/1/file/2/missing.mkv", false, false},
		{"plexmedia:item-1", false, false},
		{"localmedia:item-2", false, false},
	}
	for _, tc := range cases {
		if got := isHTTPSourceURL(tc.source); got != tc.http {
			t.Errorf("isHTTPSourceURL(%q) = %t", tc.source, got)
		}
		if got := isLocalFileSource(tc.source); got != tc.file {
			t.Errorf("isLocalFileSource(%q) = %t", tc.source, got)
		}
	}
}

func TestThumbnailPrewarmSkipsNonHTTPSources(t *testing.T) {
	manager := &ThumbnailManager{
		sourceBridge: &thumbnailSourceBridge{
			sessions: map[string]thumbnailSourceSession{},
			streamer: thumbnailStreamFunc(func(context.Context, streaming.Request) (*streaming.Response, error) {
				t.Fatal("prewarm must not open non-HTTP sources")
				return nil, nil
			}),
		},
		prewarmed: map[string]time.Time{},
	}
	manager.prewarm("localmedia:item", "/srv/media/movie.mkv", "")
	manager.prewarm("plexmedia:item", "plexmedia:item", "")
	if len(manager.prewarmed) != 0 {
		t.Fatalf("prewarmed = %v", manager.prewarmed)
	}
}
