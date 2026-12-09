package stealthproxy

import (
	"bufio"
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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

	// listenProvider optionally supplies the endpoint URL the proxy should serve
	// (the configured loopback ProxyURL); its host:port is the bind address.
	// hostsProvider optionally supplies the upstream hosts the proxy may forward
	// to (the opted-in indexers), so it cannot be used as an open forwarder.
	// Changes to either restart the proxy.
	listenProvider func() string
	hostsProvider  func() []string
	appliedListen  string
	appliedHosts   string

	// done is closed when the current process exits, so a stop can wait for the
	// port to be released before a restart binds it again.
	done chan struct{}
}

// SetListenProvider installs a source for the endpoint URL the managed proxy
// serves. A change makes Reconcile restart the proxy on the new address.
func (m *Manager) SetListenProvider(provider func() string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listenProvider = provider
}

// SetAllowedHostsProvider installs a source for the upstream hosts the proxy is
// allowed to forward to. Empty means no restriction (standalone behaviour).
func (m *Manager) SetAllowedHostsProvider(provider func() []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hostsProvider = provider
}

// target returns the listen address and allowed-host list currently configured.
// Caller holds m.mu.
func (m *Manager) target() (listen, hosts string) {
	listen = m.listen
	if m.listenProvider != nil {
		if ep := strings.TrimSpace(m.listenProvider()); ep != "" {
			listen = listenAddr(ep)
		}
	}
	if m.hostsProvider != nil {
		var clean []string
		for _, h := range m.hostsProvider() {
			if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
				clean = append(clean, h)
			}
		}
		sort.Strings(clean)
		hosts = strings.Join(clean, ",")
	}
	return listen, hosts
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
	listen, hosts := m.target()
	if m.running {
		if search == m.appliedSearchUA && grab == m.appliedGrabUA &&
			listen == m.appliedListen && hosts == m.appliedHosts {
			return // already running with the configured identity
		}
		// Operator-driven config change (rare), not a crash: restart immediately
		// to apply, without the crash backoff.
		log.Printf("[stealthproxy] configuration changed, restarting proxy to apply")
		m.stopLocked()
		m.startLocked(search, grab, listen, hosts)
		return
	}
	// Not running: relaunch (first start, or after a crash) honouring the backoff.
	if time.Since(m.lastStart) < restartBackoff {
		return
	}
	m.startLocked(search, grab, listen, hosts)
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
func proxyEnv(base []string, ldPath, listen, searchUA, grabUA, hosts string) []string {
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
	if hosts != "" {
		env = append(env, "FP_ALLOWED_HOSTS="+hosts)
	}
	return env
}

func (m *Manager) startLocked(searchUA, grabUA, listen, hosts string) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, m.binary)
	// LD_LIBRARY_PATH is per-process: only the proxy loads the bundled OpenSSL
	// 3.5.x, so its TLS fingerprint matches Prowlarr/Radarr while mediastorm's
	// own process is untouched. FP_LISTEN binds loopback; the upstream origin is
	// supplied per request via the X-FP-Upstream header. FP_PROWLARR_UA/
	// FP_RADARR_UA, when set, override the proxy's default client identities.
	cmd.Env = proxyEnv(os.Environ(), m.ldPath, listen, searchUA, grabUA, hosts)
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
	m.appliedListen = listen
	m.appliedHosts = hosts
	done := make(chan struct{})
	m.done = done
	log.Printf("[stealthproxy] started %s on %s", m.binary, listen)
	go scanProxyOutput(stdout)
	go scanProxyOutput(stderr)
	go m.wait(cmd, done)
}

func (m *Manager) wait(cmd *exec.Cmd, done chan struct{}) {
	err := cmd.Wait()
	close(done) // before taking m.mu: stopLocked may be waiting on it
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
	// Wait for the process to exit so its listening port is free before a
	// restart binds it again.
	if m.done != nil {
		select {
		case <-m.done:
		case <-time.After(5 * time.Second):
			log.Printf("[stealthproxy] timed out waiting for proxy to exit")
		}
		m.done = nil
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
