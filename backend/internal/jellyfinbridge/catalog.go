package jellyfinbridge

import (
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/mediaidentity"
	"novastream/models"
)

// titleInfo is the bridge's normalized view of a movie or series, built from
// whichever mediastorm record is at hand (metadata Title, watchlist entry,
// progress row, ...).
type titleInfo struct {
	MediaType      string // movie | series
	ID             string // mediastorm title ID as given by the source
	Name           string
	Overview       string
	Year           int
	ExternalIDs    map[string]string
	Poster         string
	Backdrop       string
	Backdrops      []string // further backdrops (Backdrop is the first)
	Logo           string
	Genres         []string
	RuntimeMinutes int
	Certification  string
	ReleaseDate    string
	Rating         float64
	CriticRating   float64 // Rotten Tomatoes, 0-100
	Status         string
	Network        string // series network, when the metadata knows it
	AddedAt        time.Time
	// trusted marks values from the metadata service (as opposed to
	// user-supplied watchlist/list records); only trusted values may replace
	// what the shared ID index already holds.
	trusted bool
}

func titleFromMetadata(t models.Title) titleInfo {
	info := titleInfo{
		MediaType:      normalizeMediaType(t.MediaType),
		ID:             t.ID,
		Name:           t.Name,
		Overview:       t.Overview,
		Year:           t.Year,
		ExternalIDs:    titleExternalIDs(t),
		Genres:         t.Genres,
		RuntimeMinutes: t.RuntimeMinutes,
		Certification:  t.Certification,
		ReleaseDate:    t.ReleaseDate,
		Status:         t.LifecycleStatus,
		Network:        strings.TrimSpace(t.Network),
		trusted:        true,
	}
	if t.Poster != nil {
		info.Poster = t.Poster.URL
	}
	if t.Backdrop != nil {
		info.Backdrop = t.Backdrop.URL
	}
	info.Backdrops = extraBackdrops(info.Backdrop, t.Backdrops)
	if t.Logo != nil {
		info.Logo = t.Logo.URL
	}
	for _, rating := range t.Ratings {
		if rating.Max > 0 && (rating.Source == "imdb" || rating.Source == "tmdb") {
			info.Rating = rating.Value / rating.Max * 10
			break
		}
	}
	for _, rating := range t.Ratings {
		if rating.Source == "tomatoes" && rating.Max > 0 && rating.Value > 0 {
			info.CriticRating = rating.Value / rating.Max * 100
		}
	}
	return info
}

func titleFromWatchlist(wi models.WatchlistItem) titleInfo {
	return titleInfo{
		MediaType:      normalizeMediaType(wi.MediaType),
		ID:             wi.ID,
		Name:           wi.Name,
		Overview:       wi.Overview,
		Year:           wi.Year,
		ExternalIDs:    wi.ExternalIDs,
		Poster:         firstNonEmpty(wi.PosterURL, wi.TextPosterURL),
		Backdrop:       firstNonEmpty(wi.BackdropURL, wi.TextBackdropURL),
		Genres:         wi.Genres,
		RuntimeMinutes: wi.RuntimeMinutes,
		ReleaseDate:    wi.ReleaseDate,
		Status:         wi.LifecycleStatus,
		AddedAt:        wi.AddedAt,
	}
}

func titleExternalIDs(t models.Title) map[string]string {
	ids := map[string]string{}
	if t.TMDBID > 0 {
		ids["tmdb"] = strconv.FormatInt(t.TMDBID, 10)
	}
	if t.TVDBID > 0 {
		ids["tvdb"] = strconv.FormatInt(t.TVDBID, 10)
	}
	if t.IMDBID != "" {
		ids["imdb"] = t.IMDBID
	}
	return ids
}

func normalizeMediaType(mt string) string {
	switch strings.ToLower(strings.TrimSpace(mt)) {
	case "series", "tv", "show", "tvshow":
		return "series"
	case "episode":
		return "episode"
	default:
		return "movie"
	}
}

// progressMediaType is normalizeMediaType for playback progress rows, or ""
// for a live channel: mediastorm records progress for live HLS sessions too
// (media type "live"), and a channel is no movie to resume.
func progressMediaType(mt string) string {
	switch strings.ToLower(strings.TrimSpace(mt)) {
	case "live", "livetv", "live-tv", "channel", "channels":
		return ""
	}
	return normalizeMediaType(mt)
}

// source returns the canonical mediastorm ID the bridge keys this title by.
func (t titleInfo) source() string {
	if t.MediaType == "series" {
		return mediaidentity.CanonicalSeriesID(t.ID, t.ExternalIDs)
	}
	return mediaidentity.CanonicalTitleID("movie", t.ID, t.ExternalIDs)
}

func (t titleInfo) refKind() string {
	if t.MediaType == "series" {
		return refSeries
	}
	return refMovie
}

func (t titleInfo) context() refContext {
	return refContext{
		Name:        t.Name,
		Year:        t.Year,
		TitleID:     t.ID,
		ExternalIDs: t.ExternalIDs,
		Poster:      t.Poster,
		Backdrop:    t.Backdrop,
		Backdrops:   t.Backdrops,
		Logo:        t.Logo,
	}
}

// titleFromRef rebuilds a titleInfo from a stored ref.
func titleFromRef(ref itemRef) titleInfo {
	mediaType := "movie"
	if ref.Kind == refSeries {
		mediaType = "series"
	}
	// The ref's source is its canonical identity (the GUID is derived from
	// it); IDs it encodes beat stored context, which other accounts' records
	// may have filled in.
	return titleInfo{
		MediaType:   mediaType,
		ID:          ref.Source,
		Name:        ref.Ctx.Name,
		Year:        ref.Ctx.Year,
		ExternalIDs: titleLevelIDs(mediaidentity.MergeExternalIDs(externalIDsFromSource(mediaType, ref.Source), ref.Ctx.ExternalIDs)),
		Poster:      ref.Ctx.Poster,
		Backdrop:    ref.Ctx.Backdrop,
		Backdrops:   ref.Ctx.Backdrops,
		Logo:        ref.Ctx.Logo,
	}
}

// userState lazily loads a profile's watchlist, progress and watch history
// once per request, so building a page of items costs three lookups total.
type userState struct {
	profileID string
	s         *Server
	once      sync.Once
	favorites map[string]bool
	progress  map[string]models.PlaybackProgress
	watched   map[string]bool
	// watchedAt is when a watched row was marked (LastPlayedDate for
	// titles watched elsewhere, e.g. synced from Trakt).
	watchedAt map[string]time.Time

	seriesOnce sync.Once
	series     *seriesWatch
	gen        uint64 // invalidation count the state was read at
}

func (s *Server) newUserState(profileID string) *userState {
	return &userState{profileID: profileID, s: s}
}

// userStateTTL bounds how stale favorite/played/progress flags may be when
// listing items; writes through the bridge invalidate immediately.
const userStateTTL = 10 * time.Second

type userStateEntry struct {
	at        time.Time
	gen       uint64
	favorites map[string]bool
	progress  map[string]models.PlaybackProgress
	watched   map[string]bool
	watchedAt map[string]time.Time
}

type userStateCache struct {
	mu      sync.Mutex
	entries map[string]userStateEntry
	// gen counts invalidations per profile. A load that started before a
	// write must not cache what it read: it would bring the old state back
	// for the TTL (a list request racing a "mark played").
	gen map[string]uint64
}

// stateGen is the profile's current invalidation count.
func (s *Server) stateGen(profileID string) uint64 {
	s.states.mu.Lock()
	defer s.states.mu.Unlock()
	return s.states.gen[profileID]
}

func (s *Server) invalidateUserState(profileID string) {
	s.states.mu.Lock()
	delete(s.states.entries, profileID)
	if s.states.gen == nil {
		s.states.gen = map[string]uint64{}
	}
	s.states.gen[profileID]++
	s.states.mu.Unlock()
	s.seriesCounts.Range(func(k, _ any) bool {
		if strings.HasPrefix(k.(string), profileID+"|") {
			s.seriesCounts.Delete(k)
		}
		return true
	})
}

func (u *userState) load() {
	u.once.Do(func() {
		u.s.states.mu.Lock()
		if e, ok := u.s.states.entries[u.profileID]; ok && time.Since(e.at) < userStateTTL {
			u.s.states.mu.Unlock()
			u.favorites, u.progress, u.watched, u.gen = e.favorites, e.progress, e.watched, e.gen
			u.watchedAt = e.watchedAt
			return
		}
		u.gen = u.s.states.gen[u.profileID]
		u.s.states.mu.Unlock()
		defer func() {
			u.s.states.mu.Lock()
			if u.s.states.entries == nil {
				u.s.states.entries = map[string]userStateEntry{}
			}
			// Written meanwhile: what this load read may be stale, so it is
			// used for this request only.
			if u.s.states.gen[u.profileID] == u.gen {
				u.s.states.entries[u.profileID] = userStateEntry{at: time.Now(), favorites: u.favorites, progress: u.progress, watched: u.watched, watchedAt: u.watchedAt, gen: u.gen}
			}
			u.s.states.mu.Unlock()
		}()
		u.favorites = map[string]bool{}
		u.progress = map[string]models.PlaybackProgress{}
		u.watched = map[string]bool{}
		u.watchedAt = map[string]time.Time{}
		if u.s.deps.Watchlist != nil {
			if items, err := u.s.deps.Watchlist.List(u.profileID); err == nil {
				for _, wi := range items {
					u.favorites[titleFromWatchlist(wi).key()] = true
				}
			}
		}
		if u.s.deps.History == nil {
			return
		}
		if rows, err := u.s.deps.History.ListPlaybackProgress(u.profileID); err == nil {
			for _, p := range rows {
				for _, key := range historyKeys(p.MediaType, p.ItemID, p.ExternalIDs, p.SeasonNumber, p.EpisodeNumber) {
					u.progress[key] = p
				}
			}
		}
		if rows, err := u.s.deps.History.ListWatchHistory(u.profileID); err == nil {
			for _, h := range rows {
				if h.Watched {
					for _, key := range historyKeys(h.MediaType, h.ItemID, h.ExternalIDs, h.SeasonNumber, h.EpisodeNumber) {
						u.watched[key] = true
						if h.WatchedAt.After(u.watchedAt[key]) {
							u.watchedAt[key] = h.WatchedAt
						}
					}
				}
			}
		}
	})
}
