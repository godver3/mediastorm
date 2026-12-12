package jellyfinbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// Favourite movies and series are the profile's mediastorm watchlist. Other
// items Jellyfin clients can mark as favourite (episodes, seasons, people,
// studios, genres) have no mediastorm counterpart; the bridge keeps those
// itself, per profile, with the item reference so they can be listed even
// after the ID index dropped them.

// maxFavoritesPerProfile bounds the bridge-kept favourites of a profile.
const maxFavoritesPerProfile = 2000

// bridgeFavoriteKinds are the item kinds whose favourites the bridge keeps.
var bridgeFavoriteKinds = map[string]bool{refEpisode: true, refSeason: true, refPerson: true, refStudio: true, refGenre: true}

// favoritesPath is where the bridge-kept favourites persist ("" keeps them
// in memory).
func favoritesPath(cacheDir string) string {
	if cacheDir == "" {
		return ""
	}
	return filepath.Join(cacheDir, "jellyfin_bridge", "favorites.json")
}

func favoriteKey(profileID, id string) string {
	return profileID + "|" + normalizeID(id)
}

type favoriteEntry struct {
	Ref   itemRef `json:"r"`
	Added int64   `json:"a"`
}

// setBridgeFavorite marks or unmarks a bridge-kept favourite.
func (s *Server) setBridgeFavorite(profileID, id string, ref itemRef, on bool) bool {
	key := favoriteKey(profileID, id)
	if !on {
		s.favorites.remove(key)
		return true
	}
	if _, ok := s.favorites.get(key); ok {
		return true
	}
	ref.Seen = 0
	raw, err := json.Marshal(favoriteEntry{Ref: ref, Added: time.Now().Unix()})
	return err == nil && s.favorites.set(key, raw)
}

// bridgeFavorites lists a profile's bridge-kept favourites of the given
// kinds, newest first, re-registering their IDs.
func (s *Server) bridgeFavorites(profileID string, kinds ...string) []string {
	type fav struct {
		id    string
		added int64
	}
	var favs []fav
	for key, raw := range s.favorites.withPrefix(profileID + "|") {
		var e favoriteEntry
		if json.Unmarshal(raw, &e) != nil || (len(kinds) > 0 && !containsFold(kinds, e.Ref.Kind)) {
			continue
		}
		id := strings.TrimPrefix(key, profileID+"|")
		if _, known := s.ids.get(id); !known {
			s.ids.put(e.Ref.Kind, e.Ref.Source, e.Ref.Ctx)
		}
		favs = append(favs, fav{id, e.Added})
	}
	sort.Slice(favs, func(i, j int) bool {
		if favs[i].added != favs[j].added {
			return favs[i].added > favs[j].added
		}
		return favs[i].id < favs[j].id
	})
	out := make([]string, len(favs))
	for i, f := range favs {
		out[i] = f.id
	}
	return out
}

// favoriteItems builds the profile's bridge-kept favourites of the given
// kinds as items.
func (s *Server) favoriteItems(ctx context.Context, p *principal, u *userState, kinds ...string) []dto.BaseItemDto {
	var out []dto.BaseItemDto
	for _, id := range s.bridgeFavorites(p.Profile.ID, kinds...) {
		if item, ok := s.itemByID(ctx, p, u, id, false); ok {
			out = append(out, item)
		}
	}
	return out
}

// isFavoriteID reports a bridge-kept favourite.
func (u *userState) isFavoriteID(id string) bool {
	if u == nil || u.s == nil || u.s.favorites == nil {
		return false
	}
	_, ok := u.s.favorites.get(favoriteKey(u.profileID, id))
	return ok
}

// withFavoriteData gives people, studios and genres their user data (they
// have nothing else to show there).
func (u *userState) withFavoriteData(item *dto.BaseItemDto) {
	if u == nil {
		return
	}
	item.UserData = &dto.UserItemData{Key: item.ID, ItemID: item.ID, IsFavorite: u.isFavoriteID(item.ID)}
}

// setFavorite marks an item as favourite, wherever its kind keeps them. It
// reports false for items that keep none.
func (s *Server) setFavorite(ctx context.Context, p *principal, id string, ref itemRef, add bool) (bool, error) {
	switch ref.Kind {
	case refMovie, refSeries:
		return true, s.setWatchlistFavorite(ctx, p, ref, add)
	case refEpisode, refSeason, refPerson, refStudio, refGenre:
		if !s.setBridgeFavorite(p.Profile.ID, id, ref, add) {
			return false, errTooManyFavorites
		}
		return true, nil
	case refChannel:
		if s.deps.SetChannelFavorite == nil {
			return false, nil
		}
		return true, s.deps.SetChannelFavorite(p.Profile.ID, ref.Source, add)
	default:
		return false, nil
	}
}

type favoriteError string

func (e favoriteError) Error() string { return string(e) }

const errTooManyFavorites = favoriteError("too many favourites")

// setWatchlistFavorite adds a movie or series to the profile's watchlist,
// or removes it.
func (s *Server) setWatchlistFavorite(ctx context.Context, p *principal, ref itemRef, add bool) error {
	if s.deps.Watchlist == nil {
		return nil
	}
	t := titleFromRef(ref)
	if add {
		// The profile's own watchlist gets metadata-derived identity, not
		// values another account put into the shared index.
		trusted := s.trustedTitle(ctx, t.MediaType, ref.Source, t)
		_, err := s.deps.Watchlist.AddOrUpdate(p.Profile.ID, models.WatchlistUpsert{
			ID: t.source(), MediaType: t.MediaType, Name: trusted.Name, Year: trusted.Year,
			PosterURL: firstNonEmpty(trusted.Poster, t.Poster), BackdropURL: firstNonEmpty(trusted.Backdrop, t.Backdrop),
			ExternalIDs: sourceExternalIDs(trusted),
		})
		return err
	}
	_, err := s.deps.Watchlist.Remove(p.Profile.ID, t.MediaType, t.source())
	return err
}

// updateUserItemData is Jellyfin's UpdateUserItemDataDto (the fields the
// bridge can store).
type updateUserItemData struct {
	IsFavorite            *bool
	Played                *bool
	PlaybackPositionTicks *int64
}

// handleUpdateUserData serves POST /UserItems/{id}/UserData: favourite,
// played and resume position in one request.
func (s *Server) handleUpdateUserData(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	id := pathVar(r, "id")
	ref, ok := s.ids.get(id)
	if !ok || !s.kidsAllowsRef(r.Context(), p.Profile, ref) {
		writeError(w, http.StatusNotFound, "Item not found")
		return
	}
	// Clients send the whole user data to change one field (the heart sends
	// Played and the position along), so only what differs is applied.
	before := s.userDataFor(r.Context(), p, s.newUserState(p.Profile.ID), id)
	var in updateUserItemData
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid user data")
		return
	}
	if in.IsFavorite != nil {
		if _, err := s.setFavorite(r.Context(), p, id, ref, *in.IsFavorite); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.views.invalidate(p.Profile.ID)
	}
	// Played is the item's own flag, as in Jellyfin: a series or season is not
	// marked through it (that is /PlayedItems, which marks every episode).
	if in.Played != nil && *in.Played != before.Played && playableRef(ref) && s.deps.History != nil {
		s.markPlayed(r.Context(), p, ref, *in.Played)
		s.views.invalidate(p.Profile.ID)
	}
	// A resume point is a progress row; clearing it (0) is left to the
	// history: mediastorm has no "forget position" without marking played.
	if in.PlaybackPositionTicks != nil && *in.PlaybackPositionTicks > 0 && *in.PlaybackPositionTicks != before.PlaybackPositionTicks && (in.Played == nil || !*in.Played) {
		s.recordProgress(r.Context(), p, id, nil, ticksToSeconds(*in.PlaybackPositionTicks), true, false)
	}
	s.invalidateUserState(p.Profile.ID)
	s.writeUserData(w, r, id)
	s.notifyUserData(r.Context(), p, id)
}

// playableRef reports items that are played themselves (not folders).
func playableRef(ref itemRef) bool {
	switch ref.Kind {
	case refMovie, refEpisode, refLocal:
		return true
	}
	return false
}
