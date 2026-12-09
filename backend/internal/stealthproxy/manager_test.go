package stealthproxy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func envHas(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

func envHasPrefix(env []string, prefix string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// proxyEnv appends LD_LIBRARY_PATH and FP_LISTEN always, and the FP_*_UA
// overrides only when non-empty so the proxy keeps its built-in defaults.
func TestProxyEnv(t *testing.T) {
	base := []string{"EXISTING=1"}

	env := proxyEnv(base, "/opt/ld", "127.0.0.1:8191", "", "", "")
	if !envHas(env, "EXISTING=1") {
		t.Error("base env not preserved")
	}
	if !envHas(env, "LD_LIBRARY_PATH=/opt/ld") {
		t.Error("missing LD_LIBRARY_PATH")
	}
	if !envHas(env, "FP_LISTEN=http://127.0.0.1:8191/") {
		t.Error("missing FP_LISTEN")
	}
	if envHasPrefix(env, "FP_PROWLARR_UA=") || envHasPrefix(env, "FP_RADARR_UA=") {
		t.Error("UA vars must be absent when overrides are empty")
	}

	env = proxyEnv(base, "/opt/ld", "127.0.0.1:8191", "Prowlarr/9 (x)", "Radarr/9 (x)", "")
	if !envHas(env, "FP_PROWLARR_UA=Prowlarr/9 (x)") {
		t.Error("missing FP_PROWLARR_UA override")
	}
	if !envHas(env, "FP_RADARR_UA=Radarr/9 (x)") {
		t.Error("missing FP_RADARR_UA override")
	}
}

// A UA change makes Reconcile restart the running proxy so the new identity
// takes effect; an unchanged UA leaves it alone.
func TestManagerRestartsOnUAChange(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process supervision test is linux-only (deploy target)")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, proxyBinaryName)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEDIASTORM_STEALTH_PROXY_DIR", dir)
	m := NewManager()

	var mu sync.Mutex
	searchUA := "Prowlarr/1"
	m.SetUAProvider(func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return searchUA, "Radarr/1"
	})

	m.Reconcile(true)
	if !m.Running() {
		t.Fatal("expected proxy running")
	}
	if m.appliedSearchUA != "Prowlarr/1" || m.appliedGrabUA != "Radarr/1" {
		t.Fatalf("applied UA = %q/%q, want Prowlarr/1//Radarr/1", m.appliedSearchUA, m.appliedGrabUA)
	}

	// Same UA: idempotent, still running.
	m.Reconcile(true)
	if !m.Running() {
		t.Fatal("expected still running after no-op reconcile")
	}

	// Changed UA: restart applied immediately (bypasses the crash backoff).
	mu.Lock()
	searchUA = "Prowlarr/2"
	mu.Unlock()
	m.Reconcile(true)
	if !m.Running() {
		t.Fatal("expected running after UA-change restart")
	}
	if m.appliedSearchUA != "Prowlarr/2" {
		t.Fatalf("applied search UA after change = %q, want Prowlarr/2", m.appliedSearchUA)
	}

	m.Reconcile(false)
	time.Sleep(50 * time.Millisecond)
	if m.Running() {
		t.Fatal("expected stopped after Reconcile(false)")
	}
}

// With no binary present the manager is inert: Available is false and Reconcile
// never starts a process (opted-in indexers fail closed at the routing layer).
func TestManagerUnavailableWithoutBinary(t *testing.T) {
	t.Setenv("MEDIASTORM_STEALTH_PROXY_DIR", t.TempDir())
	m := NewManager()
	if m.Available() {
		t.Fatal("empty dir must have no binary")
	}
	m.Reconcile(true)
	if m.Running() {
		t.Fatal("must not start without a binary")
	}
}

// With a binary present, Reconcile(true) starts the process and Reconcile(false)
// stops it — the no-process-when-disabled guarantee.
func TestManagerStartStop(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process supervision test is linux-only (deploy target)")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, proxyBinaryName)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEDIASTORM_STEALTH_PROXY_DIR", dir)
	m := NewManager()
	if !m.Available() {
		t.Fatal("binary should be discovered")
	}

	m.Reconcile(true)
	if !m.Running() {
		t.Fatal("expected proxy running after Reconcile(true)")
	}

	// Reconcile(true) again is idempotent — no second process.
	m.Reconcile(true)
	if !m.Running() {
		t.Fatal("still expected running")
	}

	m.Reconcile(false)
	if m.Running() {
		t.Fatal("expected stopped after Reconcile(false)")
	}
	// Give wait() a moment to settle without racing the assertion.
	time.Sleep(50 * time.Millisecond)
	if m.Running() {
		t.Fatal("still running after stop")
	}
}
