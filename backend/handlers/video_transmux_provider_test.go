package handlers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"novastream/services/streaming"
)

type brokenStreamProvider struct{ err error }

func (p brokenStreamProvider) Stream(context.Context, streaming.Request) (*streaming.Response, error) {
	return &streaming.Response{Body: io.NopCloser(io.MultiReader(strings.NewReader("start of the film"), errorReader{p.err})), Status: http.StatusOK}, nil
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

// A source that breaks must not look like the end of the film: FFmpeg stops in
// good order then, but the response may not.
func TestTransmuxCutsTheResponseWhenItsSourceBreaks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for ffmpeg is a shell script")
	}
	ffmpeg := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(ffmpeg, []byte("#!/bin/sh\nexec cat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, end := range []error{io.EOF, errors.New("usenet article broke off")} {
		h := NewVideoHandlerWithProvider(true, ffmpeg, "", "", brokenStreamProvider{end})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = h.streamWithTransmuxProvider(w, r, "/movie.mkv", false, true, outputFmp4)
		}))
		res, err := http.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		server.Close()
		if string(body) != "start of the film" || (err != nil) != (end != io.EOF) {
			t.Errorf("source ends with %v: read %q, %v", end, body, err)
		}
	}
}
