package nzbfetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"novastream/internal/stealthproxy"
	"novastream/models"
)

// When a stealth proxy URL is supplied, the NZB grab must hit the proxy (not the
// indexer) and carry the real indexer origin in X-FP-Upstream, while path and
// query are preserved.
func TestFetchViaRoutesThroughStealthProxy(t *testing.T) {
	var gotUpstream, gotPath, gotQuery string
	hit := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		gotUpstream = r.Header.Get(stealthproxy.UpstreamHeader)
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Disposition", `attachment; filename="R.nzb"`)
		_, _ = w.Write([]byte("<nzb>ok</nzb>"))
	}))
	defer proxy.Close()

	candidate := models.NZBResult{Title: "Release", Indexer: "Ninja"}
	data, _, err := New(nil).FetchVia(
		context.Background(), proxy.Client(), nil,
		"https://indexer.example/getnzb/abc.nzb?i=1&r=SECRET",
		candidate, "", proxy.URL,
	)
	if err != nil {
		t.Fatalf("FetchVia: %v", err)
	}
	if !hit {
		t.Fatal("proxy was not contacted")
	}
	if string(data) != "<nzb>ok</nzb>" {
		t.Fatalf("body = %q", data)
	}
	if gotUpstream != "https://indexer.example" {
		t.Fatalf("X-FP-Upstream = %q", gotUpstream)
	}
	if gotPath != "/getnzb/abc.nzb" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotQuery != "i=1&r=SECRET" {
		t.Fatalf("query = %q", gotQuery)
	}
}

// With no stealth proxy, the grab goes straight to the indexer and sets no
// upstream header.
func TestFetchWithoutStealthHitsIndexerDirectly(t *testing.T) {
	var sawUpstream string
	direct := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct = true
		sawUpstream = r.Header.Get(stealthproxy.UpstreamHeader)
		_, _ = w.Write([]byte("<nzb>ok</nzb>"))
	}))
	defer srv.Close()

	candidate := models.NZBResult{Title: "Release", Indexer: "Ninja"}
	if _, _, err := New(nil).Fetch(context.Background(), srv.Client(), nil, srv.URL+"/getnzb/a.nzb", candidate, ""); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !direct {
		t.Fatal("indexer was not contacted")
	}
	if sawUpstream != "" {
		t.Fatalf("unexpected upstream header: %q", sawUpstream)
	}
}
