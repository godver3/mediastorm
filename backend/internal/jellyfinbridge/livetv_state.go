package jellyfinbridge

import (
	"encoding/json"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// liveTVState is the bridge's own Live TV state per profile: when each
// channel was last played (the guide's "recently played" order) and where
// each recording was stopped. It is created on first use and persisted
// next to the other bridge stores.
type liveTVState struct {
	mu    sync.Mutex
	store *prefsStore
	// events watches the recordings and watchlists of profiles with open
	// sockets (dvr_events.go).
	events libraryEvents
	// images remembers series timer pictures (dvr_series.go).
	imagesMu sync.Mutex
	images   map[string]seriesTimerImage
}

// maxLiveStatePerProfile bounds the stored entries per profile; the oldest
// make room for new ones.
const maxLiveStatePerProfile = 2000

// liveStateEntry is one stored value: when it was written, and a position
// for the entries that have one.
type liveStateEntry struct {
	At       time.Time `json:"at"`
	Position float64   `json:"position,omitempty"`
}

func (s *Server) liveStore() *prefsStore {
	s.livetv.mu.Lock()
	defer s.livetv.mu.Unlock()
	if s.livetv.store == nil {
		path := ""
		if s.deps.CacheDir != "" {
			path = filepath.Join(s.deps.CacheDir, "jellyfin_bridge", "live_state.json")
		}
		s.livetv.store = newNamedPrefsStore(path, "live TV state", maxLiveStatePerProfile)
		s.dropDeletedProfiles(s.livetv.store)
	}
	return s.livetv.store
}

// dropDeletedProfiles removes the state of profiles that no longer exist,
// once when the state is loaded.
func (s *Server) dropDeletedProfiles(store *prefsStore) {
	if s.deps.Users == nil {
		return
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	exists := map[string]bool{}
	for key := range store.data {
		profileID, _, _ := strings.Cut(key, "|")
		known, seen := exists[profileID]
		if !seen {
			_, known = s.deps.Users.Get(profileID)
			exists[profileID] = known
		}
		if !known {
			delete(store.data, key)
			store.dirty = true
		}
	}
}

// stopLiveTV stops the library events and flushes and closes the Live TV
// state, if it was used.
func (s *Server) stopLiveTV() {
	s.stopLibraryEvents()
	s.livetv.mu.Lock()
	store := s.livetv.store
	s.livetv.mu.Unlock()
	if store != nil {
		store.close()
	}
}

func liveStateKey(profileID, kind, id string) string {
	return profileID + "|" + kind + "|" + id
}

func (s *Server) liveStateGet(profileID, kind, id string) (liveStateEntry, bool) {
	raw, ok := s.liveStore().get(liveStateKey(profileID, kind, id))
	if !ok {
		return liveStateEntry{}, false
	}
	var e liveStateEntry
	if json.Unmarshal(raw, &e) != nil {
		return liveStateEntry{}, false
	}
	return e, true
}

// liveStateSet stores an entry; a profile at its limit loses its oldest
// tenth first.
func (s *Server) liveStateSet(profileID, kind, id string, e liveStateEntry) {
	raw, err := json.Marshal(e)
	if err != nil {
		return
	}
	store, key := s.liveStore(), liveStateKey(profileID, kind, id)
	if store.set(key, raw) {
		return
	}
	pruneLiveState(store, profileID, maxLiveStatePerProfile/10)
	if !store.set(key, raw) {
		log.Printf("[jellyfin-bridge] live TV state of profile %s is full", profileID)
	}
}

// liveStateDelete removes an entry.
func (s *Server) liveStateDelete(profileID, kind, id string) {
	store := s.liveStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.data[liveStateKey(profileID, kind, id)]; ok {
		delete(store.data, liveStateKey(profileID, kind, id))
		store.dirty = true
	}
}

// pruneLiveState removes a profile's n oldest entries.
func pruneLiveState(store *prefsStore, profileID string, n int) {
	store.mu.Lock()
	defer store.mu.Unlock()
	type aged struct {
		key string
		at  time.Time
	}
	var entries []aged
	for key, raw := range store.data {
		if !strings.HasPrefix(key, profileID+"|") {
			continue
		}
		var e liveStateEntry
		_ = json.Unmarshal(raw, &e)
		entries = append(entries, aged{key, e.At})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
	for _, e := range entries[:min(n, len(entries))] {
		delete(store.data, e.key)
	}
	store.dirty = true
}

// --- channel favourites and recently played --------------------------------

const liveStateChannel = "channel"

// favoriteChannels is the set of the profile's favourite channel IDs, the
// favourites of its mediastorm Live TV settings.
func (s *Server) favoriteChannels(p *principal) map[string]bool {
	if s.deps.ChannelFavorites == nil {
		return nil
	}
	out := map[string]bool{}
	for _, id := range s.deps.ChannelFavorites(p.Profile.ID) {
		out[id] = true
	}
	return out
}

// noteChannelPlayed remembers that the profile tuned a channel.
func (s *Server) noteChannelPlayed(p *principal, channelID string) {
	s.liveStateSet(p.Profile.ID, liveStateChannel, channelID, liveStateEntry{At: time.Now().UTC()})
}

// channelPlayedAt is when the profile last tuned a channel (zero: never).
func (s *Server) channelPlayedAt(p *principal, channelID string) time.Time {
	e, _ := s.liveStateGet(p.Profile.ID, liveStateChannel, channelID)
	return e.At
}

// withChannelUserData fills a channel item's favourite flag and last played
// date.
func (s *Server) withChannelUserData(p *principal, item *dto.BaseItemDto, ch liveChannel, favorites map[string]bool) {
	if item.UserData == nil {
		return
	}
	item.UserData.IsFavorite = favorites[ch.ID]
	if at := s.channelPlayedAt(p, ch.ID); !at.IsZero() {
		item.UserData.LastPlayedDate = &at
	}
}

// channelOrder applies /LiveTv/Channels' IsFavorite filter and its order:
// the lineup (Jellyfin's SortName for channels is their number), Name,
// DatePlayed (recently tuned first with SortOrder=Descending), and with
// EnableFavoriteSorting the favourites ahead of the rest.
func (s *Server) channelOrder(r *http.Request, p *principal, list []numberedChannel) []numberedChannel {
	favorites := s.favoriteChannels(p)
	if fav, ok := queryBool(r, "IsFavorite"); ok {
		kept := list[:0:0]
		for _, nc := range list {
			if favorites[nc.ch.ID] == fav {
				kept = append(kept, nc)
			}
		}
		list = kept
	}
	sortBy := strings.ToLower(firstNonEmpty(append(queryList(r, "SortBy"), "")...))
	desc := strings.EqualFold(firstNonEmpty(append(queryList(r, "SortOrder"), "")...), "Descending")
	favoritesFirst, _ := queryBool(r, "EnableFavoriteSorting")
	played := map[string]time.Time{}
	if sortBy == "dateplayed" {
		for _, nc := range list {
			played[nc.ch.ID] = s.channelPlayedAt(p, nc.ch.ID)
		}
	}
	sorted := append([]numberedChannel(nil), list...)
	// compare orders two channels by the requested key: <0, 0 or >0.
	compare := func(a, b numberedChannel) int {
		switch sortBy {
		case "name":
			return strings.Compare(strings.ToLower(a.ch.Name), strings.ToLower(b.ch.Name))
		case "dateplayed":
			return played[a.ch.ID].Compare(played[b.ch.ID])
		}
		return a.number - b.number
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i], sorted[j]
		if favoritesFirst && favorites[a.ch.ID] != favorites[b.ch.ID] {
			return favorites[a.ch.ID]
		}
		if c := compare(a, b); c != 0 {
			return (c < 0) != desc
		}
		return a.number < b.number
	})
	return sorted
}

// setChannelFavorite answers POST/DELETE /UserFavoriteItems/{id} for a
// channel: it changes the profile's mediastorm favourite channels.
func (s *Server) setChannelFavorite(w http.ResponseWriter, r *http.Request, p *principal, ref itemRef, add bool) {
	id := pathVar(r, "id")
	if s.deps.SetChannelFavorite == nil {
		s.writeUserData(w, r, id)
		return
	}
	if _, _, ok := s.findChannel(r.Context(), p, ref.Source); !ok {
		writeError(w, http.StatusNotFound, "Channel not found")
		return
	}
	if err := s.deps.SetChannelFavorite(p.Profile.ID, ref.Source, add); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.invalidateUserState(p.Profile.ID)
	s.writeUserData(w, r, id)
	s.notifyUserData(r.Context(), p, id)
}
