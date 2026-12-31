package plexbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"
)

// Linking one's own Plex account, and what users and the admin see of it.

// OwnStatus is a profile's own server as the admin sees it.
type OwnStatus struct {
	ProfileID string `json:"profileId"`
	Profile   string `json:"profile,omitempty"`
	AccountID string `json:"accountId,omitempty"`
	Account   string `json:"account,omitempty"` // its name in mediastorm
	// State is "linked", "waiting" (for the approval at plex.tv) or
	// "parting" (unlinked, but plex.tv could not be told yet).
	State       string     `json:"state"`
	Owner       string     `json:"owner,omitempty"` // of the Plex account
	Running     bool       `json:"running"`
	Listed      bool       `json:"listed,omitempty"`
	Present     bool       `json:"present,omitempty"`
	Published   []string   `json:"published,omitempty"`
	Certificate *time.Time `json:"certificate,omitempty"`
	Error       string     `json:"error,omitempty"`
}

// OwnAccount is a profile's link to its user's own Plex account as that user
// sees it.
type OwnAccount struct {
	Available bool   `json:"available"` // the admin allows linking
	Linked    bool   `json:"linked"`
	Owner     string `json:"owner,omitempty"`
	LinkURL   string `json:"linkUrl,omitempty"` // waiting for the approval here
	Server    string `json:"server,omitempty"`  // its name in Plex apps
	Running   bool   `json:"running,omitempty"`
	Listed    bool   `json:"listed,omitempty"`
	Present   bool   `json:"present,omitempty"`
	// Certificate is until when secure connections work, which Plex Web needs.
	Certificate *time.Time `json:"certificate,omitempty"`
	Error       string     `json:"error,omitempty"`
}

// list is what there is, and why nothing runs if the list cannot be read.
func (o *owns) list() ([]OwnStatus, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := []OwnStatus{}
	for _, e := range o.sorted() {
		link := e.srv.link.status()
		st := OwnStatus{ProfileID: e.Profile, AccountID: e.Account, Owner: link.Owner, Running: e.up, Listed: link.Listed,
			Present: link.Present, Published: link.Published, Certificate: link.Certificate, Error: e.err}
		if st.Error == "" {
			st.Error = o.troubleLocked(link)
		}
		if p, ok := o.deps.Users.Get(e.Profile); ok {
			st.Profile = p.Name
		}
		if o.deps.Accounts != nil {
			a, _ := o.deps.Accounts.Get(e.Account)
			st.Account = a.Username
		}
		switch {
		case e.Parting != nil:
			st.State = "parting"
		case link.Linked:
			st.State = "linked"
		case link.LinkURL != "":
			st.State = "waiting"
		default:
			continue // only an identity, kept for a new link
		}
		out = append(out, st)
	}
	return out, o.broken
}

func (o *owns) status(profile, account string) OwnAccount {
	o.mu.Lock()
	defer o.mu.Unlock()
	st := OwnAccount{Available: o.onLocked()}
	e := o.all[profile]
	// A link another account made for the profile is none of this one's.
	if e == nil || e.Account != account || e.Parting != nil {
		return st
	}
	link := e.srv.link.status()
	st.Linked, st.Owner, st.LinkURL, st.Server = link.Linked, link.Owner, link.LinkURL, e.srv.name()
	st.Running, st.Listed, st.Present, st.Certificate, st.Error = e.up, link.Listed, link.Present, link.Certificate, e.err
	if st.Error == "" {
		st.Error = o.troubleLocked(link)
	}
	return st
}

// troubleLocked is what is wrong with a server apart from its own story.
func (o *owns) troubleLocked(link *AccountStatus) string {
	if o.shut != nil && o.onLocked() {
		return o.shut.Error()
	}
	return link.Error
}

// start has plex.tv open a page where the user approves the link of a
// profile, and returns its address. The server answers from then on.
func (o *owns) start(ctx context.Context, profile, account string) (string, error) {
	// A link that has ended is off plex.tv's list first: another account
	// could not claim the same identity before.
	if e := o.endedLink(profile, account); e != nil {
		if err := o.part(ctx, e); err != nil {
			return "", errParting
		}
	}
	o.mu.Lock()
	switch {
	case o.broken != nil:
		defer o.mu.Unlock()
		return "", o.broken
	case !o.onLocked():
		o.mu.Unlock()
		return "", errOwnOff
	case o.shut != nil:
		defer o.mu.Unlock()
		return "", o.shut // before the user signs in for nothing
	}
	e := o.all[profile]
	if e != nil && (e.Account != account || e.Parting != nil) {
		o.mu.Unlock()
		return "", errParting
	}
	if e == nil {
		id := make([]byte, 20)
		if _, err := rand.Read(id); err != nil {
			o.mu.Unlock()
			return "", err
		}
		e = &own{Profile: profile, Account: account, Machine: hex.EncodeToString(id)}
		o.build(e)
		o.all[profile] = e
	}
	if e.srv.link.linked() {
		o.mu.Unlock()
		return "", errors.New("already linked")
	}
	e.err = ""
	e.calls++
	o.settleLocked()
	srv := e.srv
	o.mu.Unlock()

	page, err := srv.link.startLink()

	o.mu.Lock()
	defer o.mu.Unlock()
	e.calls--
	if err != nil {
		o.settleLocked() // it need not answer then
	}
	return page, err
}

// endedLink returns a link of the profile that plex.tv still has to forget;
// one that another account made ends here.
func (o *owns) endedLink(profile, account string) *own {
	o.mu.Lock()
	defer o.mu.Unlock()
	e := o.all[profile]
	if e == nil {
		return nil
	}
	if e.Parting == nil && e.Account != account {
		o.partingLocked(e)
		o.saveLocked()
	}
	if e.Parting == nil {
		return nil
	}
	return e
}

// unlink ends a profile's link, or the wait for one. When plex.tv cannot be
// told now, that is made up for later.
func (o *owns) unlink(ctx context.Context, profile string) error {
	o.mu.Lock()
	e := o.all[profile]
	switch {
	case e == nil:
		o.mu.Unlock()
		return errNotLinked
	case e.Parting != nil:
	case e.srv.link.linked():
		o.partingLocked(e)
	default:
		e.err = ""
		o.haltLocked([]*own{e})
		if !e.srv.link.linked() {
			o.settleLocked()
			o.mu.Unlock()
			return nil
		}
		o.partingLocked(e) // the approval came through just before
	}
	o.saveLocked()
	o.mu.Unlock()
	_ = o.part(ctx, e) // seen in the status
	return nil
}

// Own tells a user about the link of a profile of their account.
func (c *Controller) Own(profileID, accountID string) OwnAccount {
	if o := c.owns(); o != nil {
		return o.status(profileID, accountID)
	}
	return OwnAccount{}
}

// LinkOwn starts linking a profile with its user's own Plex account and
// returns the plex.tv page where the user approves it.
func (c *Controller) LinkOwn(ctx context.Context, profileID, accountID string) (string, error) {
	if o := c.owns(); o != nil {
		return o.start(ctx, profileID, accountID)
	}
	return "", errOwnOff
}

// UnlinkOwn ends the link of a profile with its user's own Plex account.
func (c *Controller) UnlinkOwn(ctx context.Context, profileID string) error {
	if o := c.owns(); o != nil {
		return o.unlink(ctx, profileID)
	}
	return errNotLinked
}

func (c *Controller) owns() *owns {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.own
}
