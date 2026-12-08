package stealthproxy

import (
	"bufio"
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// proxyBinaryName is the self-contained .NET proxy published into the image.
const proxyBinaryName = "fpproxy"

// restartBackoff bounds how quickly a crashed proxy is relaunched by Reconcile.
const restartBackoff = 3 * time.Second

// Manager supervises the bundled stealth-proxy process. mediastorm owns its
// lifecycle: the process runs only while the feature is enabled (at least one
// indexer opted in and the endpoint is loopback) and is stopped otherwise — so
// nothing runs when the feature is off. It mirrors the iroh host supervisor.
//
// The manager is a no-op when the proxy binary is absent (e.g. a plain
// mediastorm image, or local dev): Available() is false and Reconcile never
// starts anything. Opted-in indexers then fail closed at the routing layer
// rather than leaking a direct connection.
type Manager struct {
	mu        sync.Mutex
	binary    string // resolved binary path, or "" when not present
	ldPath    string // LD_LIBRARY_PATH for the bundled OpenSSL 3.5.x
	listen    string // host:port to bind
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	running   bool
	lastStart time.Time
	lastErr   string
}

// NewManager resolves the proxy binary and bundled OpenSSL location from the
// image (overridable via MEDIASTORM_STEALTH_PROXY_DIR / _LD / _URL).
func NewManager() *Manager {
	dir := strings.TrimSpace(os.Getenv("MEDIASTORM_STEALTH_PROXY_DIR"))
	if dir == "" {
		dir = "/opt/stealthproxy"
	}
	ld := strings.TrimSpace(os.Getenv("MEDIASTORM_STEALTH_PROXY_LD"))
	if ld == "" {
		ld = filepath.Join(dir, "openssl35")
	}
	m := &Manager{ldPath: ld, listen: listenAddr(DefaultEndpoint())}
	bin := filepath.Join(dir, proxyBinaryName)
	if st, err := os.Stat(bin); err == nil && !st.IsDir() {
		m.binary = bin
	}
	return m
}

// Available reports whether a proxy binary is present to run.
func (m *Manager) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.binary != ""
}

// Running reports whether the proxy process is currently up.
func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Reconcile drives the process toward desired: start it when wanted and not
// already running (and a binary exists), stop it when not wanted. Restarts after
// a crash are rate-limited by restartBackoff.
func (m *Manager) Reconcile(desired bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if desired {
		if m.binary == "" || m.running {
			return
		}
		if time.Since(m.lastStart) < restartBackoff {
			return
		}
		m.startLocked()
		return
	}
	if m.running {
		m.stopLocked()
	}
}

// Run reconciles once immediately, then on every tick, until ctx is cancelled;
// desired is evaluated fresh each time so settings changes take effect, and a
// crashed proxy is relaunched while still desired. Stops the process on exit.
func (m *Manager) Run(ctx context.Context, desired func() bool, interval time.Duration) {
	m.Reconcile(eval(desired))
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.Stop()
			return
		case <-t.C:
			m.Reconcile(eval(desired))
		}
	}
}

// Stop terminates the process if running.
func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running {
		m.stopLocked()
	}
}

func eval(desired func() bool) bool {
	if desired == nil {
		return false
	}
	return desired()
}

func (m *Manager) startLocked() {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, m.binary)
	// LD_LIBRARY_PATH is per-process: only the proxy loads the bundled OpenSSL
	// 3.5.x, so its TLS fingerprint matches Prowlarr/Radarr while mediastorm's
	// own process is untouched. FP_LISTEN binds loopback; the upstream origin is
	// supplied per request via the X-FP-Upstream header.
	cmd.Env = append(os.Environ(),
		"LD_LIBRARY_PATH="+m.ldPath,
		"FP_LISTEN=http://"+m.listen+"/",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		m.lastErr = err.Error()
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		m.lastErr = err.Error()
		return
	}
	if err := cmd.Start(); err != nil {
		cancel()
		m.lastErr = err.Error()
		log.Printf("[stealthproxy] start failed: %v", err)
		return
	}
	m.cmd = cmd
	m.cancel = cancel
	m.running = true
	m.lastStart = time.Now()
	m.lastErr = ""
	log.Printf("[stealthproxy] started %s on %s", m.binary, m.listen)
	go scanProxyOutput(stdout)
	go scanProxyOutput(stderr)
	go m.wait(cmd)
}

func (m *Manager) wait(cmd *exec.Cmd) {
	err := cmd.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != cmd {
		return // superseded by a stop/restart
	}
	m.cmd = nil
	m.cancel = nil
	m.running = false
	if err != nil {
		m.lastErr = err.Error()
		log.Printf("[stealthproxy] process exited: %v (will relaunch if still enabled)", err)
		return
	}
	log.Printf("[stealthproxy] process exited")
}

func (m *Manager) stopLocked() {
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
	}
	m.cmd = nil
	m.running = false
	log.Printf("[stealthproxy] stopped")
}

func scanProxyOutput(r io.Reader) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			log.Printf("[stealthproxy] %s", line)
		}
	}
}
