package jellyfinbridge

import (
	"context"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// The bridge is also the core of other bridges (plexbridge): they authenticate
// their own clients and translate, while libraries, access rules, playback and
// watch state stay in one place and behave the same in every app.

// Caller is a client another bridge has authenticated.
type Caller struct {
	Session  models.Session
	Profile  models.User
	Client   string
	Device   string
	DeviceID string
	Version  string
	// OneItemPerEpisode lists a file that holds several episodes once per
	// episode, as Plex does; Jellyfin lists it once, numbered 5-6.
	OneItemPerEpisode bool
	// LiveBacklog: a live channel's timeshift window reaches back into the
	// source's own DVR window from the tune-in on, as a Plex live session's
	// recording does; jellyfin-web counts from the start of playback instead.
	LiveBacklog bool
	// TimersOwnRule: a programme that has a timer names the series timer that
	// made it, if one did. Jellyfin also names one that only fits the title.
	TimersOwnRule bool
}

type callerKey struct{}

// callerPrincipal is the caller ServeAs vouches for. Only this package can
// put one into a context.
func callerPrincipal(r *http.Request) (*principal, bool) {
	p, ok := r.Context().Value(callerKey{}).(*principal)
	return p, ok
}

// ServeAs answers a Jellyfin API request in-process on behalf of caller.
func (s *Server) ServeAs(w http.ResponseWriter, r *http.Request, caller Caller) {
	p := &principal{Session: caller.Session, Profile: caller.Profile, Client: clientInfo{
		Client: caller.Client, Device: caller.Device, DeviceID: caller.DeviceID, Version: caller.Version,
		Token: caller.Session.Token,
	}, onePerEpisode: caller.OneItemPerEpisode, liveBacklog: caller.LiveBacklog, timersOwnRule: caller.TimersOwnRule}
	s.coreOnce.Do(func() { s.coreHandler = lowercasePath(s.router()) })
	s.coreHandler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, p)))
}

// ServeAs answers on behalf of another bridge's caller. It works while the
// Jellyfin listener is off: the server then runs without one.
func (c *Controller) ServeAs(w http.ResponseWriter, r *http.Request, caller Caller) {
	srv := c.coreServer()
	if srv == nil {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	srv.ServeAs(w, r, caller)
}

// Seasons counts a show's seasons, all and those besides its specials, when
// that is known without asking the metadata services: for a local show from
// its files, for another once its details were read.
func (c *Controller) Seasons(ctx context.Context, caller Caller, id string) (all, numbered int, ok bool) {
	srv := c.coreServer()
	if srv == nil {
		return 0, 0, false
	}
	ref, ok := srv.ids.get(id)
	if !ok {
		return 0, 0, false
	}
	switch ref.Kind {
	case refLocalSeries:
		g, ok := srv.findLocalGroup(ctx, &principal{Session: caller.Session, Profile: caller.Profile}, ref.Ctx.Extra, ref.Ctx.ViewKey)
		if !ok {
			return 0, 0, false
		}
		for _, season := range g.Seasons {
			all++
			if season.SeasonNumber > 0 {
				numbered++
			}
		}
		return all, numbered, all > 0
	case refSeries:
		if tally, ok := srv.seasons.Load(normalizeID(id)); ok {
			return tally.(seasonTally).all, tally.(seasonTally).numbered, true
		}
	}
	return 0, 0, false
}

func (c *Controller) coreServer() *Server {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.server != nil {
		return c.server
	}
	if c.idle != nil || c.deps == nil {
		return c.idle
	}
	var cfg = c.running
	if c.deps.Settings != nil {
		if current, err := c.deps.Settings(); err == nil {
			cfg = current
		}
	}
	if c.ensureID != nil {
		if withID, err := c.ensureID(); err != nil {
			log.Printf("[jellyfin-bridge] could not persist server id: %v", err)
		} else if strings.TrimSpace(withID.ServerID) != "" {
			cfg.ServerID = withID.ServerID
		}
	}
	c.idle = New(*c.deps, cfg)
	return c.idle
}

// dropIdleLocked ends the listener-less server; both would write the same
// files.
func (c *Controller) dropIdleLocked(ctx context.Context) {
	if c.idle == nil {
		return
	}
	if err := c.idle.Shutdown(ctx); err != nil {
		log.Printf("[jellyfin-bridge] shutdown: %v", err)
	}
	c.idle = nil
}

// ItemHome describes where an item lives.
type ItemHome struct {
	// View is the ID of the only library holding the item ("": any library
	// of its type lists it).
	View string
	// File: the item is a file with known contents; asking for its playback
	// information searches and downloads nothing.
	File bool
	// Files: the item is itself a library of files.
	Files bool
}

// ItemHome looks an item ID up for a profile.
func (c *Controller) ItemHome(profileID, id string) (ItemHome, bool) {
	srv := c.coreServer()
	if srv == nil {
		return ItemHome{}, false
	}
	ref, ok := srv.ids.get(id)
	if !ok {
		return ItemHome{}, false
	}
	switch ref.Kind {
	case refView:
		return ItemHome{Files: strings.HasPrefix(ref.Ctx.ViewKey, localViewPrefix)}, true
	case refLocal, refLocalSeries, refLocalSeason:
		return ItemHome{View: deriveID(refView, profileID+":"+localViewPrefix+ref.Ctx.Extra), File: ref.Kind == refLocal}, true
	case refRecording:
		return ItemHome{View: deriveID(refView, profileID+":"+viewRecordings), File: true}, true
	}
	return ItemHome{}, true
}

// LocalItem finds the file a local library has of a movie or episode. History
// knows titles by their catalog identity, which a file shares.
func (c *Controller) LocalItem(ctx context.Context, caller Caller, id string) (string, bool) {
	srv := c.coreServer()
	if srv == nil {
		return "", false
	}
	ref, ok := srv.ids.get(id)
	if !ok {
		return "", false
	}
	key := ""
	switch ref.Kind {
	case refMovie:
		key = "movie|" + titleFromRef(ref).source()
	case refEpisode:
		key = "episode|" + strings.ToLower(ref.Source)
	default:
		return "", false
	}
	local, ok := srv.localIndex(ctx, &principal{Session: caller.Session, Profile: caller.Profile})[key]
	return local, ok
}

type localIndexEntry struct {
	at    time.Time
	items map[string]string // identity -> item ID
}

// localIndex maps the identities of a profile's local movies and episodes to
// their item IDs, every episode of a file that holds several its own.
func (s *Server) localIndex(ctx context.Context, p *principal) map[string]string {
	if v, ok := s.localIDs.Load(p.Profile.ID); ok && time.Since(v.(localIndexEntry).at) < viewCacheTTL {
		return v.(localIndexEntry).items
	}
	items := map[string]string{}
	add := func(list []dto.BaseItemDto) {
		for _, it := range list {
			if ref, ok := s.ids.get(it.ID); ok {
				if kind, id, ok := localProgressIdentity(ref); ok && items[kind+"|"+id] == "" {
					items[kind+"|"+id] = it.ID
				}
			}
		}
	}
	for _, lib := range s.localLibraries(ctx, p) {
		for _, g := range s.localLibraryGroups(ctx, p, lib.ID) {
			if lib.Type == "show" {
				add(s.localEpisodeItems(nil, lib.ID, g, -1, true))
			} else if it, ok := s.localMovieItem(nil, lib.ID, g); ok {
				add([]dto.BaseItemDto{it})
			}
		}
	}
	s.localIDs.Store(p.Profile.ID, localIndexEntry{time.Now(), items})
	return items
}

// mayPicture reports whether a known caller may see an item's own pictures.
// Another bridge has shorter IDs, which could be guessed.
func (s *Server) mayPicture(r *http.Request, p *principal, ref itemRef) bool {
	switch ref.Kind {
	case refRecording:
		return ref.Ctx.ProfileID == p.Profile.ID
	case refLocal, refLocalSeries, refLocalSeason:
		return ref.Ctx.Extra == "" || slices.ContainsFunc(s.localLibraries(r.Context(), p), func(l localLibrary) bool { return l.ID == ref.Ctx.Extra })
	}
	return true
}
