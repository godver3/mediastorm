package plexbridge

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
)

// ---- linking

var errChanged = errors.New("the settings changed or the wait was given up meanwhile: link it again")

// startLink asks plex.tv for a PIN and returns the page where the owner
// approves it; the server links itself once that happened.
func (l *link) startLink() (string, error) {
	l.mu.Lock()
	if l.st.ServerToken != "" {
		l.mu.Unlock()
		return "", errors.New("already linked")
	}
	if l.pin != nil && time.Now().Before(l.pin.expires) {
		u := l.pin.url
		l.mu.Unlock()
		return u, nil
	}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	pin, err := l.tv.createPin(ctx)
	cancel()
	if err != nil {
		return "", err
	}
	life := time.Duration(pin.ExpiresIn) * time.Second
	if life <= 0 || life > 30*time.Minute {
		life = 30 * time.Minute
	}
	wait, stop := context.WithTimeout(context.Background(), life)
	p := &pendingPin{url: l.tv.authURL(pin.Code), expires: time.Now().Add(life), cancel: stop}
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		stop()
		return "", errChanged
	}
	if l.pin != nil {
		l.pin.cancel()
	}
	l.pin = p
	l.mu.Unlock()
	go l.waitPin(wait, p, pin)
	return p.url, nil
}

func (l *link) waitPin(ctx context.Context, p *pendingPin, pin tvPin) {
	defer func() {
		l.mu.Lock()
		if l.pin == p {
			l.pin = nil
		}
		l.mu.Unlock()
		p.cancel()
	}()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		got, err := l.tv.checkPin(ctx, pin.ID, pin.Code)
		if status(err) == http.StatusNotFound {
			return // expired
		}
		if err != nil || got.AuthToken == "" {
			continue
		}
		if err := l.claim(ctx, got.AuthToken, ""); err != nil {
			l.fail("linking failed: %v", err)
		}
		return
	}
}

// claim links the server to the account of a token, or by a code from
// plex.tv/claim. The account token is used only here and not kept.
func (l *link) claim(ctx context.Context, account, code string) error {
	l.mu.Lock()
	if l.st.ServerToken != "" {
		l.mu.Unlock()
		return errors.New("already linked")
	}
	l.mu.Unlock()
	var who tvUser
	var err error
	if account != "" {
		if who, err = l.tv.user(ctx, account, false); err != nil {
			return err
		}
		if code, err = l.tv.claimToken(ctx, account); err != nil {
			return err
		}
	}
	if !strings.HasPrefix(code, "claim-") {
		return errors.New("a claim code starts with claim-")
	}
	turn := l.s.claiming(l.tv.machine)
	turn.Lock()
	defer turn.Unlock()
	if ctx.Err() != nil {
		return errChanged
	}
	// From here on plex.tv may list the server. Giving up no longer stops the
	// requests: what plex.tv lists is either kept here or taken back.
	asking, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	token, err := l.tv.exchange(asking, code)
	if err != nil {
		return err
	}
	owner, err := l.tv.user(asking, token, true)
	if err == nil && account != "" && owner.ID != who.ID {
		err = errors.New("plex.tv linked the server to another account")
	}
	l.mu.Lock()
	if err == nil && (l.stopped || ctx.Err() != nil || l.st.ServerToken != "") {
		err = errChanged // the server was replaced, or the wait given up
	}
	if err != nil {
		linked := l.st.ServerToken != ""
		l.mu.Unlock()
		if !linked { // else it is the same entry on the list
			back, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if gone := l.removeDevice(back, token); gone != nil {
				log.Printf("[plex-bridge] plex.tv may list a server that was not linked in the end: %v", gone)
			}
		}
		return err
	}
	l.st.ServerToken, l.st.OwnerID, l.st.OwnerName, l.st.Subscription = token, owner.ID, owner.name(), owner.Subscription.Active
	l.st.Members = []linkMember{{ID: owner.ID, UUID: owner.UUID, Name: owner.name(), Owner: true, Home: true}}
	// With each link plex.tv gives the server a new name, so the certificate
	// is of no use any more. The count of requests goes by the machine.
	l.st.CertPending = false
	l.cert.Store(nil)
	removeCert(l.dir)
	l.lastErr, l.published, l.pubAt, l.listed, l.ownerAt = "", nil, time.Time{}, false, time.Now()
	l.pubs, l.asking, l.refused, l.certTry = backoff{}, backoff{}, 0, time.Time{}
	l.index()
	l.saveLocked()
	l.mu.Unlock()
	log.Printf("[plex-bridge] linked to the Plex account %q", owner.name())
	l.startWork()
	return nil
}

// unlink removes the server from the account and forgets the account.
func (l *link) unlink(ctx context.Context) error {
	l.mu.Lock()
	token := l.st.ServerToken
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
	if l.pin != nil {
		l.pin.cancel()
		l.pin = nil
	}
	l.mu.Unlock()
	// Nothing of the old link may land after it is gone.
	l.work.Wait()
	var err error
	if token != "" {
		err = l.removeDevice(ctx, token)
	}
	l.forget()
	if err != nil {
		// Then the owner removes it under Authorized Devices; another account
		// could not claim it before.
		return errors.New("forgotten here, but plex.tv still lists the server: remove it under Authorized Devices at plex.tv")
	}
	log.Printf("[plex-bridge] unlinked from plex.tv")
	return nil
}

// forget drops everything about the account, here only.
func (l *link) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	// The limits of plex.tv on certificates outlast the link.
	l.st = linkState{SetupID: l.st.SetupID, CertAsked: l.st.CertAsked, CertFor: l.st.CertFor, CertAsks: l.st.CertAsks, CertBlocked: l.st.CertBlocked}
	l.published, l.listed, l.lastErr = nil, false, ""
	l.pubs, l.asking, l.refused = backoff{}, backoff{}, 0
	l.verdicts = map[string]tokenVerdict{}
	l.present.Store(false)
	l.cert.Store(nil)
	removeCert(l.dir)
	l.index()
	l.saveLocked()
}

// leave takes the server off its account's list at plex.tv. What is kept here
// stays, so that it can be tried again.
func (l *link) leave(ctx context.Context) error {
	l.mu.Lock()
	token := l.st.ServerToken
	l.mu.Unlock()
	if token == "" {
		return nil
	}
	return l.removeDevice(ctx, token)
}

// removeDevice takes the server off its account's list at plex.tv.
func (l *link) removeDevice(ctx context.Context, token string) error {
	list, err := l.tv.devices(ctx, token)
	if err != nil {
		return err
	}
	for _, d := range list {
		if d.Identifier == l.tv.machine && strings.Contains(d.Provides, "server") {
			return l.tv.deleteDevice(ctx, token, d.ID)
		}
	}
	return nil
}
