package stealthproxy

import (
	"net/http"
	"testing"
)

func mustReq(t *testing.T, rawURL string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest(%q): %v", rawURL, err)
	}
	return req
}

func TestRewriteEmptyProxyIsNoop(t *testing.T) {
	req := mustReq(t, "https://indexer.example/api?t=search&q=x")
	if err := Rewrite(req, ""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.URL.String() != "https://indexer.example/api?t=search&q=x" {
		t.Fatalf("url changed: %s", req.URL.String())
	}
	if got := req.Header.Get(UpstreamHeader); got != "" {
		t.Fatalf("upstream header set on no-op: %q", got)
	}
}

func TestRewriteReroutesAndPreservesPathQuery(t *testing.T) {
	req := mustReq(t, "https://indexer.example/api?t=search&q=Test+Movie&apikey=secret")
	if err := Rewrite(req, "http://127.0.0.1:8191"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.URL.Scheme != "http" || req.URL.Host != "127.0.0.1:8191" {
		t.Fatalf("not rerouted: %s", req.URL.String())
	}
	if req.URL.Path != "/api" {
		t.Fatalf("path not preserved: %q", req.URL.Path)
	}
	if req.URL.RawQuery != "t=search&q=Test+Movie&apikey=secret" {
		t.Fatalf("query not preserved: %q", req.URL.RawQuery)
	}
	if got := req.Header.Get(UpstreamHeader); got != "https://indexer.example" {
		t.Fatalf("upstream header = %q", got)
	}
}

func TestRewritePrependsProxyBasePath(t *testing.T) {
	req := mustReq(t, "https://idx.example/getnzb/a.nzb?i=1")
	if err := Rewrite(req, "http://proxy.local:9000/stealth/"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if req.URL.Host != "proxy.local:9000" || req.URL.Path != "/stealth/getnzb/a.nzb" {
		t.Fatalf("base path not prepended: %s", req.URL.String())
	}
	if got := req.Header.Get(UpstreamHeader); got != "https://idx.example" {
		t.Fatalf("upstream header = %q", got)
	}
}

func TestRewriteRejectsBadProxyURL(t *testing.T) {
	req := mustReq(t, "https://idx.example/api")
	if err := Rewrite(req, "://nope"); err == nil {
		t.Fatal("expected error for invalid proxy URL")
	}
	if req.URL.Host != "idx.example" {
		t.Fatalf("request mutated on error: %s", req.URL.String())
	}
}

func TestRewriteRejectsNonAbsoluteRequest(t *testing.T) {
	req := &http.Request{URL: mustReq(t, "https://x/").URL}
	req.URL.Scheme = ""
	req.URL.Host = ""
	if err := Rewrite(req, "http://127.0.0.1:8191"); err == nil {
		t.Fatal("expected error for non-absolute request target")
	}
}
