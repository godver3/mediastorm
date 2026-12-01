package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDirectLoopbackOnlyRejectsProxiedRequests(t *testing.T) {
	h := directLoopbackOnlyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	cases := map[string]string{
		"":                        "",
		"X-Mediastorm-Iroh-Proxy": "1",
		"X-Forwarded-For":         "10.0.0.5",
	}
	for header, value := range cases {
		req := httptest.NewRequest(http.MethodGet, "/api/debug/pprof/heap", nil)
		req.RemoteAddr = "127.0.0.1:50000"
		if header != "" {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := http.StatusForbidden
		if header == "" {
			want = http.StatusOK
		}
		if rec.Code != want {
			t.Errorf("header %q: status = %d, want %d", header, rec.Code, want)
		}
	}
}
