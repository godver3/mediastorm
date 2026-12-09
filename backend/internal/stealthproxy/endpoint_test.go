package stealthproxy

import "testing"

func TestDefaultEndpoint(t *testing.T) {
	if got := DefaultEndpoint(); got != DefaultProxyURL {
		t.Fatalf("default => %q", got)
	}
	t.Setenv("MEDIASTORM_STEALTH_PROXY_URL", "http://127.0.0.1:9999")
	if got := DefaultEndpoint(); got != "http://127.0.0.1:9999" {
		t.Fatalf("override => %q", got)
	}
}

func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:8191": true,
		"http://localhost:8191": true,
		"http://[::1]:8191":     true,
		"http://10.0.0.5:8191":  false,
		"https://proxy.example": false,
		"":                      false,
		"not a url":             false,
	}
	for in, want := range cases {
		if got := IsLoopback(in); got != want {
			t.Errorf("IsLoopback(%q)=%v want %v", in, got, want)
		}
	}
}

func TestListenAddr(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:8191": "127.0.0.1:8191",
		"http://localhost:7000": "localhost:7000",
		"http://127.0.0.1":      "127.0.0.1:8191",
		"":                      "127.0.0.1:8191",
	}
	for in, want := range cases {
		if got := listenAddr(in); got != want {
			t.Errorf("listenAddr(%q)=%q want %q", in, got, want)
		}
	}
}
