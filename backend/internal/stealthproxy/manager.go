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

	// uaProvider optionally supplies the Prowlarr (search/caps) and Radarr (grab)
	// User-Agents the proxy should present, read fresh at each (re)start. nil or
	// empty strings leave the proxy's built-in defaults in place.
	uaProvider func() (search, grab string)
	// appliedSearchUA/appliedGrabUA are the UAs the running process was started
	// with, so Reconcile can restart it when the configured identity changes.
	appliedSearchUA string
	appliedGrabUA   string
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

// SetUAProvider installs a source for the Prowlarr (search/caps) and Radarr
// (grab) User-Agents the managed proxy should present. It is read at each
// (re)start; a change to the returned values makes Reconcile restart the proxy
// so the new identity takes effect. Pass nil to keep the proxy's own defaults.
func (m *Manager) SetUAProvider(provider func() (search, grab string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uaProvider = provider
}

// ua returns the currently configured User-Agents (trimmed), or empty strings
// when no provider is set. Caller holds m.mu.
func (m *Manager) ua() (search, grab string) {
	if m.uaProvider == nil {
		return "", ""
	}
	s, g := m.uaProvider()
	return strings.TrimSpace(s), strings.TrimSpace(g)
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
	if !desired {
		if m.running {
			m.stopLocked()
		}
		return
	}
	if m.binary == "" {
		return
	}
	search, grab := m.ua()
	if m.running {
		if search == m.appliedSearchUA && grab == m.appliedGrabUA {
			return // already running with the configured identity
		}
		// Operator-driven identity change (rare), not a crash: restart immediately
		// to apply, without the crash backoff.
		log.Printf("[stealthproxy] user-agent changed, restarting proxy to apply")
		m.stopLocked()
		m.startLocked(search, grab)
		return
	}
	// Not running: relaunch (first start, or after a crash) honouring the backoff.
	if time.Since(m.lastStart) < restartBackoff {
		return
	}
	m.startLocked(search, grab)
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

// proxyEnv builds the environment for the proxy process. The User-Agent
// overrides are added only when non-empty so the proxy keeps its built-in
// Prowlarr/Radarr defaults otherwise.
func proxyEnv(base []string, ldPath, listen, searchUA, grabUA string) []string {
	env := append(base,
		"LD_LIBRARY_PATH="+ldPath,
		"FP_LISTEN=http://"+listen+"/",
	)
	if searchUA != "" {
		env = append(env, "FP_PROWLARR_UA="+searchUA)
	}
	if grabUA != "" {
		env = append(env, "FP_RADARR_UA="+grabUA)
	}
	return env
}

func (m *Manager) startLocked(searchUA, grabUA string) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, m.binary)
	// LD_LIBRARY_PATH is per-process: only the proxy loads the bundled OpenSSL
	// 3.5.x, so its TLS fingerprint matches Prowlarr/Radarr while mediastorm's
	// own process is untouched. FP_LISTEN binds loopback; the upstream origin is
	// supplied per request via the X-FP-Upstream header. FP_PROWLARR_UA/
	// FP_RADARR_UA, when set, override the proxy's default client identities.
	cmd.Env = proxyEnv(os.Environ(), m.ldPath, m.listen, searchUA, grabUA)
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
	m.appliedSearchUA = searchUA
	m.appliedGrabUA = grabUA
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
