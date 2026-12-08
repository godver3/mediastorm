package stealthproxy

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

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
