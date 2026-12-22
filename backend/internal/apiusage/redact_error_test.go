package apiusage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestDoRedactsCredentialsInURLPathFromErrors(t *testing.T) {
	const secret = "SECRET-TOKEN"
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/redirect/") {
			w.Header().Set("Location", "https://addon.example/"+secret+"/%zz")
			w.WriteHeader(http.StatusFound)
			return
		}
		<-release
	}))
	defer server.Close()
	defer close(release)

	for name, tc := range map[string]struct {
		path    string
		timeout bool
	}{
		"timeout":      {path: "/%7B%22auth_token%22%3A%22" + secret + "%22%7D/stream/movie/tt1.json?apikey=" + secret, timeout: true},
		"bad redirect": {path: "/redirect/" + secret},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, server.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Do(&http.Client{Timeout: 50 * time.Millisecond}, "PenguPlay", "Stream search", req)
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error exposes the credential: %v", err)
			}
			if !strings.Contains(err.Error(), server.URL) {
				t.Fatalf("error should still name the host: %v", err)
			}
			var requestErr *url.Error
			if !errors.As(err, &requestErr) {
				t.Fatalf("error type lost: %T", err)
			}
			if tc.timeout && (!requestErr.Timeout() || !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("timeout cause lost: %v", err)
			}
		})
	}
}
