package handlers

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/models"
)

// PlexBridgeStatus is the bridge listener's state.
type PlexBridgeStatus struct {
	Running   bool   `json:"running"`
	Port      int    `json:"port,omitempty"`
	MachineID string `json:"machineId,omitempty"`
	Error     string `json:"error,omitempty"`
	PlexTV    any    `json:"plexTv,omitempty"` // the link to a Plex account
	Own       any    `json:"own,omitempty"`    // the servers of people's own accounts
	OwnError  string `json:"ownError,omitempty"`
	// Refused are profiles in the settings whose account has expired or is gone.
	Refused []string `json:"refused,omitempty"`
	// LocalLocked: the profile for networks without sign-in asks for a PIN.
	LocalLocked bool `json:"localLocked,omitempty"`
}

// PlexBridgeController starts and stops the bridge and links it to plex.tv.
type PlexBridgeController interface {
	Apply(config.PlexBridgeSettings) error
	Status() PlexBridgeStatus
	Link() (string, error)
	Claim(ctx context.Context, code string) error
	Unlink(ctx context.Context) error
	Sync(ctx context.Context) error
	UnlinkOwn(ctx context.Context, profileID string) error
}

// PlexBridgeAdmin serves the Plex bridge's settings and whether it runs.
// Saving applies at once.
type PlexBridgeAdmin struct {
	cfg   *config.Manager
	ctrl  PlexBridgeController
	users interface {
		Get(id string) (models.User, bool)
	}
}

func NewPlexBridgeAdmin(cfg *config.Manager, ctrl PlexBridgeController, users interface {
	Get(id string) (models.User, bool)
}) *PlexBridgeAdmin {
	return &PlexBridgeAdmin{cfg: cfg, ctrl: ctrl, users: users}
}

func (a *PlexBridgeAdmin) write(w http.ResponseWriter, s config.PlexBridgeSettings) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"settings": s, "status": a.ctrl.Status()})
}

// Get returns the bridge settings and its status.
func (a *PlexBridgeAdmin) Get(w http.ResponseWriter, r *http.Request) {
	s, err := a.cfg.Load()
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.write(w, s.PlexBridge)
}

// Put saves the bridge settings and starts, stops or restarts the bridge.
func (a *PlexBridgeAdmin) Put(w http.ResponseWriter, r *http.Request) {
	var in config.PlexBridgeSettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil {
		writeBridgeError(w, http.StatusBadRequest, "invalid settings: "+err.Error())
		return
	}
	if in.Port == 0 {
		in.Port = config.DefaultPlexBridgePort
	}
	if in.Port < 1 || in.Port > 65535 {
		writeBridgeError(w, http.StatusBadRequest, "port must be between 1 and 65535")
		return
	}
	in.Host = strings.TrimSpace(in.Host)
	in.ServerName = strings.TrimSpace(in.ServerName)
	in.LocalProfileID = strings.TrimSpace(in.LocalProfileID)
	networks := []string{}
	for _, n := range in.LocalNetworks {
		if n = strings.TrimSpace(n); n == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(n); err != nil && net.ParseIP(n) == nil {
			writeBridgeError(w, http.StatusBadRequest, "not an address or network: "+n)
			return
		}
		networks = append(networks, n)
	}
	in.LocalNetworks = networks
	// Profiles that are gone since they were chosen lapse. A new choice has to
	// exist.
	cur, err := a.cfg.Load()
	if err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if in.LocalProfileID != "" {
		if _, ok := a.users.Get(in.LocalProfileID); !ok && in.LocalProfileID == cur.PlexBridge.LocalProfileID {
			in.LocalProfileID = ""
		} else if !ok {
			writeBridgeError(w, http.StatusBadRequest, "unknown profile")
			return
		}
	}
	profiles := map[string]string{}
	for plexID, profile := range in.Profiles {
		plexID, profile = strings.TrimSpace(plexID), strings.TrimSpace(profile)
		if profile == "" {
			continue
		}
		if _, err := strconv.ParseInt(plexID, 10, 64); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "not a Plex user ID: "+plexID)
			return
		}
		if _, ok := a.users.Get(profile); !ok && profile == cur.PlexBridge.Profiles[plexID] {
			continue
		} else if !ok {
			writeBridgeError(w, http.StatusBadRequest, "unknown profile")
			return
		}
		profiles[plexID] = profile
	}
	in.Profiles = profiles
	if len(in.Profiles) == 0 {
		in.Profiles = nil
	}
	uris := []string{}
	for _, u := range in.PublishURLs {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u == "" {
			continue
		}
		// plex.tv adds the secure names itself; it wants plain addresses.
		p, err := url.Parse(u)
		if err != nil || p.Scheme != "http" || p.Hostname() == "" || p.Port() == "" || p.Path != "" {
			writeBridgeError(w, http.StatusBadRequest, "an address looks like http://192.168.1.5:32400, not "+u)
			return
		}
		uris = append(uris, u)
	}
	in.PublishURLs = uris
	if len(uris) == 0 {
		in.PublishURLs = nil
	}
	if err := a.cfg.Update(func(s *config.Settings) error {
		s.PlexBridge = in
		return nil
	}); err != nil {
		writeBridgeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// A listener that cannot start (port in use) is reported in the status;
	// the settings stay saved.
	_ = a.ctrl.Apply(in)
	a.write(w, in)
}

// Link starts linking the bridge with a Plex account; the answer names the
// plex.tv page where the owner approves it.
func (a *PlexBridgeAdmin) Link(w http.ResponseWriter, r *http.Request) {
	u, err := a.ctrl.Link()
	if err != nil {
		writeBridgeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"url": u})
}

// Claim links the bridge with a code from plex.tv/claim.
func (a *PlexBridgeAdmin) Claim(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&in); err != nil {
		writeBridgeError(w, http.StatusBadRequest, "invalid request")
		return
	}
	a.act(w, r, func(ctx context.Context) error { return a.ctrl.Claim(ctx, in.Code) })
}

// Unlink removes the bridge from its Plex account.
func (a *PlexBridgeAdmin) Unlink(w http.ResponseWriter, r *http.Request) {
	a.act(w, r, a.ctrl.Unlink)
}

// Sync asks plex.tv again who may use the bridge.
func (a *PlexBridgeAdmin) Sync(w http.ResponseWriter, r *http.Request) {
	a.act(w, r, a.ctrl.Sync)
}

// UnlinkOwn ends the link of a profile with its user's own Plex account.
func (a *PlexBridgeAdmin) UnlinkOwn(w http.ResponseWriter, r *http.Request) {
	a.act(w, r, func(ctx context.Context) error { return a.ctrl.UnlinkOwn(ctx, mux.Vars(r)["profileID"]) })
}

func (a *PlexBridgeAdmin) act(w http.ResponseWriter, r *http.Request, fn func(context.Context) error) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := fn(ctx); err != nil {
		writeBridgeError(w, http.StatusBadGateway, err.Error())
		return
	}
	a.Get(w, r)
}
