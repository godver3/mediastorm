package plexbridge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"novastream/config"
	"novastream/models"
)

// Own accounts. A Plex server always belongs to one Plex account, so everyone
// who links their own gets a server of their own beside the main one: with an
// identity, a certificate and an event stream of its own, for one profile and
// that account only. All are reached on the main one's port (shared_port.go),
// and what the profile keeps is common to them.
//
// What there is stands in own_accounts.json; each server's files are in a
// folder named after its identity. The admin's switch stops these servers and
// starts them again without touching the links. A link ends when its user or
// the admin removes it, or when its profile is deleted or goes to another
// account. plex.tv is told then or, when it is away, later.

const (
	// ownEvery is how often servers are held against settings and profiles.
	ownEvery = 30 * time.Second
	// Until plex.tv has taken an unlinked server off its list, it is asked
	// again this often and this long.
	partEvery = 10 * time.Minute
	partFor   = 7 * 24 * time.Hour
)

var (
	errOwnOff  = errors.New("own Plex accounts are not switched on")
	errParting = errors.New("plex.tv has not taken the previous link off its list yet: try again later")
)

// own is a profile's own server.
type own struct {
	Profile string `json:"profile"`
	Account string `json:"account"`
	Machine string `json:"machineId"`
	// Parting is when the link was removed, while plex.tv does not know yet.
	Parting *time.Time `json:"parting,omitempty"`

	srv    *Server // always there; it answers while up
	up     bool
	err    string    // why it does not run, or why linking failed
	calls  int       // requests to start linking under way
	asked  time.Time // when plex.tv was last told about the parting
	asking sync.Mutex
}

// owns runs the servers of people's own accounts.
type owns struct {
	deps   Deps
	common func() *common

	open atomic.Pointer[[]*Server] // those that are up

	mu     sync.Mutex
	cfg    config.PlexBridgeSettings
	shut   error           // why the port they share is not open
	all    map[string]*own // by profile
	loaded bool
	broken error  // the list cannot be read: nothing may be written over it
	saved  string // the list as it is on disk
	stop   context.CancelFunc
	done   chan struct{}
}

func newOwns(deps Deps, shared func() *common) *owns {
	return &owns{deps: deps, common: shared, all: map[string]*own{}}
}

func (o *owns) root() string { return within(bridgeDir(o.deps.CacheDir), "own") }

func (o *owns) listFile() string { return within(bridgeDir(o.deps.CacheDir), "own_accounts.json") }

func (e *own) folder(root string) string { return within(root, e.Machine) }

// servers are those that answer now. Every request asks for them, so it does
// not wait for one that is being stopped.
func (o *owns) servers() []*Server {
	if list := o.open.Load(); list != nil {
		return *list
	}
	return nil
}

func (o *owns) openLocked() {
	list := []*Server{}
	for _, e := range o.sorted() {
		if e.up {
			list = append(list, e.srv)
		}
	}
	o.open.Store(&list)
}

// build makes the server of e anew, not started yet.
func (o *owns) build(e *own) {
	e.srv = newServer(o.deps, o.cfg, e.Machine, e.folder(o.root()), o.common(), &only{e.Profile, e.Account})
	e.up = false
}

var machinePattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (o *owns) loadLocked() {
	if o.loaded {
		return
	}
	o.loaded = true
	raw, err := os.ReadFile(o.listFile())
	if errors.Is(err, fs.ErrNotExist) || o.listFile() == "" {
		return
	}
	var list []*own
	if err == nil {
		err = json.Unmarshal(raw, &list)
	}
	if err != nil {
		o.broken = fmt.Errorf("the list of own Plex accounts cannot be read: %w", err)
		log.Printf("[plex-bridge] %v", o.broken)
		return
	}
	for _, e := range list {
		// The identity names a folder, which may be deleted.
		if e == nil || e.Profile == "" || !machinePattern.MatchString(e.Machine) || o.all[e.Profile] != nil {
			continue
		}
		o.build(e)
		o.all[e.Profile] = e
	}
	o.saved = string(raw)
}

func (o *owns) saveLocked() {
	raw, err := json.Marshal(o.sorted())
	if err != nil || o.broken != nil || string(raw) == o.saved || len(o.all) == 0 && o.saved == "" {
		return
	}
	if err := writeSecret(o.listFile(), raw); err != nil {
		log.Printf("[plex-bridge] list of own Plex accounts not saved: %v", err)
		return
	}
	o.saved = string(raw)
}

func (o *owns) sorted() []*own {
	list := make([]*own, 0, len(o.all))
	for _, e := range o.all {
		list = append(list, e)
	}
	slices.SortFunc(list, func(a, b *own) int { return cmp.Compare(a.Profile, b.Profile) })
	return list
}

func (o *owns) onLocked() bool { return o.cfg.Enabled && o.cfg.OwnAccounts && o.broken == nil }

// apply brings the servers in line with the settings, and keeps them so. shut
// is why the main server does not listen, if it should.
func (o *owns) apply(cfg config.PlexBridgeSettings, shut error) {
	if o.deps.CacheDir == "" {
		return // nowhere to keep identities
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg, o.shut = cfg, shut
	o.loadLocked()
	o.settleLocked()
	if o.stop == nil {
		ctx, cancel := context.WithCancel(context.Background())
		o.stop, o.done = cancel, make(chan struct{})
		go o.watch(ctx, o.done)
	}
}

func (o *owns) watch(ctx context.Context, done chan struct{}) {
	defer close(done)
	tick := time.NewTicker(ownEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			o.sweep(ctx, time.Now())
		}
	}
}

// sweep holds the servers against settings and profiles, and tells plex.tv of
// the links that ended.
func (o *owns) sweep(ctx context.Context, now time.Time) {
	o.mu.Lock()
	o.settleLocked()
	var parting []*own
	for _, e := range o.sorted() {
		if e.Parting != nil && now.Sub(e.asked) >= partEvery {
			parting = append(parting, e)
		}
	}
	o.mu.Unlock()
	for _, e := range parting {
		if err := o.part(ctx, e); err != nil && ctx.Err() == nil {
			log.Printf("[plex-bridge] an unlinked server of an own account is still on the list of plex.tv: %v", err)
		}
	}
}

// has reports whether the profile e serves is still there and still belongs to
// the account that linked it.
func (o *owns) has(e *own) bool {
	p, ok := o.deps.Users.Get(e.Profile)
	if !ok || p.AccountID != e.Account {
		return false
	}
	if o.deps.Accounts == nil || e.Account == "" || e.Account == models.DefaultAccountID {
		return true
	}
	_, ok = o.deps.Accounts.Get(e.Account)
	return ok
}

// settleLocked stops and starts servers until they are as the settings want
// them.
func (o *owns) settleLocked() {
	if len(o.all) == 0 || o.broken != nil {
		return
	}
	on := o.onLocked() && o.shut == nil
	// Without a single profile the list of them has not been read.
	known := len(o.deps.Users.ListAll()) > 0
	var gone, stop []*own
	for _, e := range o.sorted() {
		if known && !o.has(e) {
			if e.srv.link.linked() {
				o.partingLocked(e)
			} else if e.calls == 0 {
				gone = append(gone, e)
				continue
			}
		}
		if !on {
			e.err = ""
		}
		linked := e.Parting == nil && e.srv.link.linked()
		wanted := linked || e.Parting == nil && (e.srv.link.waiting() || e.calls > 0)
		if e.up && (!on || !wanted) {
			if msg := e.srv.link.status().Error; !linked && msg != "" {
				e.err = msg
			} else if e.srv.link.waiting() {
				e.err = errChanged.Error()
			}
			stop = append(stop, e)
		}
	}
	o.haltLocked(append(stop, gone...))
	for _, e := range gone {
		// An approval may have come through until the server stood still.
		if e.srv.link.linked() {
			o.partingLocked(e)
		} else {
			o.dropLocked(e)
		}
	}
	for _, e := range o.all {
		// One that waited for its approval has stopped waiting if it had to stop.
		if on && !e.up && e.Parting == nil && (e.srv.link.linked() || e.calls > 0) {
			e.srv.link.start()
			e.up, e.err = true, ""
		}
	}
	o.openLocked()
	o.saveLocked()
}

// haltLocked stops servers, all at once: one may wait for a running stream.
func (o *owns) haltLocked(list []*own) {
	var wg sync.WaitGroup
	for _, e := range list {
		wg.Go(func() { _ = e.srv.Shutdown(context.Background()) })
	}
	wg.Wait()
	for _, e := range list {
		o.build(e)
	}
	o.openLocked() // until now they refused for themselves
}

// partingLocked ends a link: nobody gets in from now on, and plex.tv is told.
func (o *owns) partingLocked(e *own) {
	if e.Parting != nil {
		return
	}
	now := time.Now()
	e.Parting, e.err, e.asked = &now, "", time.Time{}
	o.haltLocked([]*own{e})
}

// dropLocked forgets a server with its identity and files.
func (o *owns) dropLocked(e *own) {
	if o.all[e.Profile] != e {
		return
	}
	delete(o.all, e.Profile)
	if dir := e.folder(o.root()); dir != "" && filepath.Dir(dir) == o.root() {
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("[plex-bridge] files of an own server not deleted: %v", err)
		}
	}
	o.saveLocked()
}

// part has plex.tv take an unlinked server off its owner's list. Until that
// worked the server's token is kept, for nothing but this.
func (o *owns) part(ctx context.Context, e *own) error {
	e.asking.Lock()
	defer e.asking.Unlock()
	o.mu.Lock()
	if e.Parting == nil || o.all[e.Profile] != e {
		o.mu.Unlock()
		return nil // done meanwhile
	}
	since := *e.Parting
	e.asked = time.Now()
	l := e.srv.link
	o.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := l.leave(ctx)

	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case err == nil:
		// The identity stays for a new link of this profile, and with it the
		// count of its certificate requests.
		l.forget()
		e.Parting = nil
		log.Printf("[plex-bridge] a server of an own account was unlinked from plex.tv")
		if !o.has(e) {
			o.dropLocked(e)
		}
	case status(err) == 401 || time.Since(since) > partFor:
		// The token is void or plex.tv out of reach for good. Whatever
		// plex.tv still lists, this identity cannot change it.
		o.dropLocked(e)
	default:
		return err
	}
	o.saveLocked()
	return nil
}

// close stops all servers for good.
func (o *owns) close() {
	o.mu.Lock()
	stop, done := o.stop, o.done
	o.stop = nil
	o.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg.Enabled = false // nothing starts any more
	var wg sync.WaitGroup
	for _, e := range o.all {
		wg.Go(func() { _ = e.srv.Shutdown(context.Background()) })
	}
	wg.Wait()
}
