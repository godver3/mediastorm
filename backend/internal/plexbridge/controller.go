package plexbridge

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/config"
)

// Controller runs the bridge while it is enabled: the main server and those of
// people's own accounts.
type Controller struct {
	mu      sync.Mutex
	deps    *Deps
	server  *Server
	running config.PlexBridgeSettings
	lastErr error
	retry   *time.Timer // tries again to start the main server
	own     *owns

	sharing sync.Mutex
	shared  *common
}

// common is what all servers share, read from disk once one is there.
func (c *Controller) common(cacheDir string) *common {
	c.sharing.Lock()
	defer c.sharing.Unlock()
	if c.shared == nil {
		c.shared = newCommon(bridgeDir(cacheDir))
	}
	return c.shared
}

// Status describes the bridge for the admin page.
type Status struct {
	Running   bool           `json:"running"`
	Port      int            `json:"port,omitempty"`
	MachineID string         `json:"machineId,omitempty"`
	Error     string         `json:"error,omitempty"`
	PlexTV    *AccountStatus `json:"plexTv,omitempty"`
	Own       []OwnStatus    `json:"own,omitempty"` // people's own accounts
	OwnError  string         `json:"ownError,omitempty"`
	// Refused are profiles the settings name for the main server but which
	// may not be used: their account has expired or is gone.
	Refused []string `json:"refused,omitempty"`
	// LocalLocked: the profile for networks without sign-in asks for a PIN.
	LocalLocked bool `json:"localLocked,omitempty"`
}

// AccountStatus describes the link to plex.tv.
type AccountStatus struct {
	Linked      bool          `json:"linked"`
	Owner       string        `json:"owner,omitempty"`
	PlexPass    bool          `json:"plexPass,omitempty"`
	LinkURL     string        `json:"linkUrl,omitempty"` // waiting for the owner to approve here
	Users       []AccountUser `json:"users,omitempty"`
	Published   []string      `json:"published,omitempty"`
	Listed      bool          `json:"listed,omitempty"`  // plex.tv lists the server to the owner
	Present     bool          `json:"present,omitempty"` // the event stream is open
	Certificate *time.Time    `json:"certificate,omitempty"`
	Synced      *time.Time    `json:"synced,omitempty"`
	Error       string        `json:"error,omitempty"`
}

// AccountUser is someone plex.tv lets use the server.
type AccountUser struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Owner      bool   `json:"owner,omitempty"`
	Home       bool   `json:"home,omitempty"`
	Restricted bool   `json:"restricted,omitempty"`
}

var (
	errNotRunning = errors.New("the Plex bridge is not running")
	errRestarts   = errors.New("the Plex bridge is restarting")
)

// retryEvery is how often a main server that could not start is tried again:
// its port may be free later.
const retryEvery = 30 * time.Second

func (c *Controller) current() (*Server, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.server == nil {
		return nil, errNotRunning
	}
	return c.server, nil
}

// Link starts linking with a Plex account and returns the plex.tv page where
// the owner approves it.
func (c *Controller) Link() (string, error) {
	s, err := c.current()
	if err != nil {
		return "", err
	}
	return s.link.startLink()
}

// Claim links with a code from plex.tv/claim.
func (c *Controller) Claim(ctx context.Context, code string) error {
	s, err := c.current()
	if err != nil {
		return err
	}
	return s.link.claim(ctx, "", strings.TrimSpace(code))
}

// Unlink removes the server from its Plex account.
func (c *Controller) Unlink(ctx context.Context) error {
	s, err := c.current()
	if err != nil {
		return err
	}
	return s.link.unlink(ctx)
}

// Sync asks plex.tv again who may use the server.
func (c *Controller) Sync(ctx context.Context) error {
	s, err := c.current()
	if err != nil {
		return err
	}
	return s.link.sync(ctx)
}

func (l *link) status() *AccountStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := &AccountStatus{Linked: l.st.ServerToken != "", Owner: l.st.OwnerName, PlexPass: l.st.Subscription, Published: l.published, Listed: l.listed, Present: l.present.Load(), Error: l.lastErr}
	if l.pin != nil {
		st.LinkURL = l.pin.url
	}
	if !st.Linked {
		return st
	}
	for _, m := range l.st.Members {
		st.Users = append(st.Users, AccountUser{ID: strconv.FormatInt(m.ID, 10), Name: m.Name, Owner: m.Owner, Home: m.Home, Restricted: m.Restricted})
	}
	if c := l.cert.Load(); c != nil && c.Leaf != nil {
		t := c.Leaf.NotAfter
		st.Certificate = &t
	}
	if !l.st.Synced.IsZero() {
		t := l.st.Synced
		st.Synced = &t
	}
	return st
}

// NewController returns a controller that starts nothing until Configure.
func NewController() *Controller { return &Controller{} }

// Configure hands the controller mediastorm's services.
func (c *Controller) Configure(deps Deps) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deps = &deps
	c.own = newOwns(deps, func() *common { return c.common(deps.CacheDir) })
}

// Apply starts, stops or restarts the bridge for cfg. Only the address needs
// a restart; everything else is read live. The error is the main server's,
// whose port the servers of own accounts share.
func (c *Controller) Apply(cfg config.PlexBridgeSettings) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.deps == nil {
		return errors.New("plex bridge is not configured yet")
	}
	return c.applyLocked(cfg)
}

func (c *Controller) applyLocked(cfg config.PlexBridgeSettings) error {
	c.giveUpLocked()
	moves := c.server != nil && (cfg.Host != c.running.Host || cfg.Port != c.running.Port)
	if !cfg.Enabled {
		c.own.apply(cfg, nil)
	} else if moves {
		// The guests go first: their apps' open sockets end with them, not
		// with the port. They start again below and publish the new address.
		c.own.apply(cfg, errRestarts)
	}
	if c.server != nil && (!cfg.Enabled || moves) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		c.stopLocked(ctx)
		cancel()
	}
	before := c.lastErr
	c.lastErr = nil
	if !cfg.Enabled {
		return nil
	}
	if c.server == nil {
		c.lastErr = c.startLocked(cfg)
	}
	c.own.apply(cfg, c.lastErr)
	if c.lastErr != nil {
		if before == nil || before.Error() != c.lastErr.Error() {
			log.Printf("[plex-bridge] not started, trying again every %s: %v", retryEvery, c.lastErr)
		}
		c.retryLocked(cfg, retryEvery)
	}
	return c.lastErr
}

func (c *Controller) retryLocked(cfg config.PlexBridgeSettings, wait time.Duration) {
	var t *time.Timer
	t = time.AfterFunc(wait, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.retry == t { // else the settings changed meanwhile, or it is over
			_ = c.applyLocked(cfg)
		}
	})
	c.retry = t
}

func (c *Controller) giveUpLocked() {
	if c.retry != nil {
		c.retry.Stop()
		c.retry = nil
	}
}

func (c *Controller) startLocked(cfg config.PlexBridgeSettings) error {
	id, err := EnsureMachineID(c.deps.CacheDir)
	if err != nil {
		// Apps would see a new server after every restart.
		log.Printf("[plex-bridge] could not persist machine id: %v", err)
	}
	srv := newServer(*c.deps, cfg, id, bridgeDir(c.deps.CacheDir), c.common(c.deps.CacheDir), nil)
	srv.guests = c.own.servers
	if err := srv.Start(); err != nil {
		_ = srv.Shutdown(context.Background())
		return err
	}
	c.server, c.running = srv, cfg
	return nil
}

func (c *Controller) stopLocked(ctx context.Context) {
	if err := c.server.Shutdown(ctx); err != nil {
		log.Printf("[plex-bridge] shutdown: %v", err)
	}
	c.server = nil
	log.Printf("[plex-bridge] stopped")
}

// Status reports whether the bridge runs and why it does not.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	var st Status
	if c.own != nil {
		var err error
		if st.Own, err = c.own.list(); err != nil {
			st.OwnError = err.Error()
		}
	}
	if c.server != nil {
		st.Running, st.Port, st.MachineID = true, c.server.port(), c.server.machineID
		st.PlexTV = c.server.link.status()
		st.Refused = c.server.refused()
		st.LocalLocked = c.server.locked(c.server.settings().LocalProfileID)
	}
	if c.lastErr != nil {
		st.Error = c.lastErr.Error()
	}
	return st
}

// Shutdown stops the bridge (mediastorm shutting down).
func (c *Controller) Shutdown(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.giveUpLocked()
	if c.own != nil {
		c.own.close()
	}
	if c.server != nil {
		c.stopLocked(ctx)
	}
	c.sharing.Lock()
	defer c.sharing.Unlock()
	if c.shared != nil {
		c.shared.ids.close() // stores what is not stored yet
		c.shared = nil
	}
}
