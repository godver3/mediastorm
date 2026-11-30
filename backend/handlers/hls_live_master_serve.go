package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// serveLiveHLSMaster serves a trimmed master playlist (liveHLSPick.Master) to FFmpeg on loopback,
// at an unguessable path, until stop is called or ctx ends. FFmpeg reads it over HTTP rather than
// from a file so the run's HTTP input options (user agent, headers, reconnect) still apply: FFmpeg
// rejects them for a file input. The playlists it lists are absolute, so FFmpeg fetches them (with
// those options) from the provider directly.
func serveLiveHLSMaster(ctx context.Context, body string) (playlistURL string, stop func(), err error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		listener.Close()
		return "", nil, err
	}
	path := "/" + hex.EncodeToString(token[:]) + "/master.m3u8"
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-store")
			io.WriteString(w, body)
		}),
	}
	go server.Serve(listener)
	done := make(chan struct{})
	var once sync.Once
	stop = func() {
		once.Do(func() {
			close(done)
			server.Close()
		})
	}
	go func() {
		select {
		case <-ctx.Done():
			stop()
		case <-done:
		}
	}()
	return "http://" + listener.Addr().String() + path, stop, nil
}
