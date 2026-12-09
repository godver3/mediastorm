package stealthproxy

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestProxyEnvAllowedHosts(t *testing.T) {
	env := proxyEnv(nil, "/ld", "127.0.0.1:8191", "", "", "a.example,b.example")
	if !envHas(env, "FP_ALLOWED_HOSTS=a.example,b.example") {
		t.Fatalf("missing FP_ALLOWED_HOSTS: %v", env)
	}
	if envHasPrefix(proxyEnv(nil, "/ld", "x:1", "", "", ""), "FP_ALLOWED_HOSTS=") {
		t.Fatal("FP_ALLOWED_HOSTS must be absent when empty")
	}
}

// The bind address follows the configured loopback endpoint, and the allowed
// host list is normalised so ordering/case changes do not trigger restarts.
func TestManagerTarget(t *testing.T) {
	m := &Manager{listen: "127.0.0.1:8191"}
	m.SetListenProvider(func() string { return "http://127.0.0.1:9000" })
	m.SetAllowedHostsProvider(func() []string { return []string{" B.example ", "a.example", ""} })
	listen, hosts := m.target()
	if listen != "127.0.0.1:9000" {
		t.Errorf("listen = %q, want 127.0.0.1:9000", listen)
	}
	if hosts != "a.example,b.example" {
		t.Errorf("hosts = %q", hosts)
	}
	m.SetListenProvider(func() string { return "" })
	if listen, _ := m.target(); listen != "127.0.0.1:8191" {
		t.Errorf("empty endpoint should keep default, got %q", listen)
	}
}

// A listen-address change restarts the running proxy, and the stop waits for
// the old process to exit before the new one starts.
func TestManagerRestartsOnListenChange(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, proxyBinaryName)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEDIASTORM_STEALTH_PROXY_DIR", dir)
	m := NewManager()
	var mu sync.Mutex
	endpoint := "http://127.0.0.1:8191"
	m.SetListenProvider(func() string { mu.Lock(); defer mu.Unlock(); return endpoint })
	m.Reconcile(true)
	defer m.Stop()
	if !m.Running() {
		t.Fatal("proxy not started")
	}
	m.mu.Lock()
	first := m.cmd
	m.mu.Unlock()

	mu.Lock()
	endpoint = "http://127.0.0.1:9000"
	mu.Unlock()
	m.Reconcile(true)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == first || m.appliedListen != "127.0.0.1:9000" {
		t.Fatalf("expected restart on 127.0.0.1:9000, applied=%q", m.appliedListen)
	}
	if first.ProcessState == nil {
		t.Fatal("old process should have exited before restart")
	}
}
