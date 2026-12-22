package plexbridge

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// Titles from Plex's own catalogue (Discover, the watchlist, plex.tv's
// search) carry Plex's guids: plex://movie/…, plex://show/…, plex://season/…,
// plex://episode/…. Plex Web offers to play one when a server of the user's
// has it: it asks each server for /library/all?type=N&guid=… (a season:
// show.guid and season.index) and takes what is in a library. A Plex Media
// Server knows these guids from matching its files. The bridge asks Plex's
// metadata service what a guid names (title, year, IMDb, TMDb and TVDb ids;
// for an episode its show and numbers) and finds that title in the core.

const metadataHost = "metadata.provider.plex.tv"

// catalogued is what Plex's catalogue says about a guid.
type catalogued struct {
	kind            string // movie, show, season, episode
	title, original string
	year            int
	ids             map[string]string // imdb, tmdb, tvdb
	show            string            // an episode's or season's show (guid)
	season, episode int
}

type catalogEntry struct {
	c     catalogued
	found bool
	until time.Time
}

// catalogue remembers answers of Plex's metadata service: a title's guid
// stays the same, so one answer serves every app that asks.
type catalogue struct {
	mu   sync.Mutex
	seen map[string]catalogEntry
}

const catalogueSize = 2000

var plexGUID = regexp.MustCompile(`^plex://(movie|show|season|episode)/([0-9a-f]{1,40})$`)

// lookup asks Plex's metadata service about a plex:// guid, as the server.
func (l *link) lookup(ctx context.Context, guid string) (catalogued, bool) {
	m := plexGUID.FindStringSubmatch(guid)
	if m == nil {
		return catalogued{}, false
	}
	now := time.Now()
	l.cat.mu.Lock()
	e, hit := l.cat.seen[guid]
	l.cat.mu.Unlock()
	if hit && now.Before(e.until) {
		return e.c, e.found
	}
	l.mu.Lock()
	token := l.st.ServerToken
	l.mu.Unlock()
	if token == "" {
		return catalogued{}, false
	}
	var out struct {
		MediaContainer struct {
			Metadata []struct {
				Type, Title, OriginalTitle string
				GrandparentGUID            string `json:"grandparentGuid"`
				ParentGUID                 string `json:"parentGuid"`
				Year, Index, ParentIndex   int
				// "guid" names the item itself, "Guid" lists its other
				// ids: without a field of its own, "guid" would land in
				// GUID (keys match regardless of case) and fail.
				Self string                `json:"guid"`
				GUID []struct{ ID string } `json:"Guid"`
			}
		}
	}
	err := l.tv.json(ctx, call{method: http.MethodGet, host: metadataHost, path: "/library/metadata/" + m[2], token: token, server: true}, &out)
	e = catalogEntry{until: now.Add(24 * time.Hour)}
	switch {
	case err == nil && len(out.MediaContainer.Metadata) > 0:
		md := out.MediaContainer.Metadata[0]
		c := catalogued{kind: md.Type, title: md.Title, original: md.OriginalTitle, year: md.Year, ids: map[string]string{}}
		for _, g := range md.GUID {
			if scheme, id, ok := strings.Cut(g.ID, "://"); ok && id != "" {
				c.ids[scheme] = id
			}
		}
		switch c.kind {
		case "episode":
			c.show, c.season, c.episode = md.GrandparentGUID, md.ParentIndex, md.Index
		case "season":
			c.show, c.season = md.ParentGUID, md.Index
		}
		e.c, e.found = c, true
	case err == nil || status(err) == http.StatusNotFound:
		e.until = now.Add(time.Hour) // not in the catalogue
	default:
		log.Printf("[plex-bridge] Plex catalogue, %s: %v", guid, err)
		return catalogued{}, false // ask again next time
	}
	l.cat.mu.Lock()
	if l.cat.seen == nil || len(l.cat.seen) >= catalogueSize {
		l.cat.seen = map[string]catalogEntry{}
	}
	l.cat.seen[guid] = e
	l.cat.mu.Unlock()
	return e.c, e.found
}

// handleCatalogued answers /library/all for a title of Plex's catalogue:
// the item of the core it names, or nothing.
func (s *Server) handleCatalogued(w http.ResponseWriter, r *http.Request) {
	c := container().set("allowSync", false).set("identifier", libraryID)
	var items []dto.BaseItemDto
	if it, ok := s.catalogued(r); ok {
		items = append(items, it)
	}
	all := s.sections(r)
	s.page(w, r, c, items, func(it dto.BaseItemDto) view { return view{section: s.sectionOf(r, all, it)} })
}

func (s *Server) catalogued(r *http.Request) (dto.BaseItemDto, bool) {
	guid, season := param(r, "guid"), -1
	if guid == "" {
		guid, season = param(r, "show.guid"), intParam(r, "season.index", -1)
	}
	c, ok := s.link.lookup(r.Context(), guid)
	if !ok {
		return dto.BaseItemDto{}, false
	}
	switch {
	case c.kind == "movie":
		return s.titleOf(r, c, dto.KindMovie)
	case c.kind == "show" && season >= 0:
		show, ok := s.titleOf(r, c, dto.KindSeries)
		if !ok {
			return show, false
		}
		return s.seasonOf(r, show, season)
	case c.kind == "show":
		return s.titleOf(r, c, dto.KindSeries)
	}
	sc, ok := s.link.lookup(r.Context(), c.show)
	if !ok || sc.kind != "show" {
		return dto.BaseItemDto{}, false
	}
	show, ok := s.titleOf(r, sc, dto.KindSeries)
	if !ok {
		return show, false
	}
	if c.kind == "season" {
		return s.seasonOf(r, show, c.season)
	}
	return s.episodeOf(r, show, c.season, c.episode)
}

func (s *Server) episodeOf(r *http.Request, show dto.BaseItemDto, season, number int) (dto.BaseItemDto, bool) {
	for _, ep := range s.episodes(r, show) {
		if deref(ep.ParentIndexNumber) == season && deref(ep.IndexNumber) == number {
			return ep, true
		}
	}
	return dto.BaseItemDto{}, false
}

// handleMatches finds the title that hints describe: a guid, or a name with
// its year, for an episode its show's name with season and number.
func (s *Server) handleMatches(w http.ResponseWriter, r *http.Request) {
	it, ok := s.catalogued(r)
	if !ok {
		it, ok = s.hinted(r)
	}
	c := container().set("allowSync", false).set("identifier", libraryID).set("size", 0)
	if ok {
		c.set("size", 1).add(s.metadata(it, view{section: s.sectionOf(r, s.sections(r), it), req: r}).set("score", 100))
	}
	reply(w, r, c)
}

func (s *Server) hinted(r *http.Request) (dto.BaseItemDto, bool) {
	c := catalogued{title: strings.TrimSpace(param(r, "title")), year: intParam(r, "year", 0), ids: map[string]string{}}
	if scheme, id, ok := strings.Cut(param(r, "guid"), "://"); ok && id != "" {
		c.ids[scheme] = id // imdb://tt0032138
	}
	kind := plexType[param(r, "type")]
	if kind == dto.KindEpisode {
		c = catalogued{title: strings.TrimSpace(param(r, "grandparentTitle")), year: intParam(r, "grandparentYear", 0)}
	}
	if c.title == "" {
		return dto.BaseItemDto{}, false
	}
	switch kind {
	case dto.KindMovie, dto.KindSeries:
		return s.titleOf(r, c, kind)
	case dto.KindEpisode:
		season, number := intParam(r, "parentIndex", -1), intParam(r, "index", -1)
		show, ok := s.titleOf(r, c, dto.KindSeries)
		if !ok || season < 0 || number < 0 {
			return dto.BaseItemDto{}, false
		}
		return s.episodeOf(r, show, season, number)
	}
	return dto.BaseItemDto{}, false
}

// titleOf finds a film or show of the catalogue in the core by its name:
// the result with one of its ids, else the one of that name and year.
func (s *Server) titleOf(r *http.Request, c catalogued, kind string) (dto.BaseItemDto, bool) {
	names := []string{c.title}
	if c.original != "" && !strings.EqualFold(c.original, c.title) {
		names = append(names, c.original)
	}
	for _, name := range names {
		found, _ := s.list(r, "/items", url.Values{"SearchTerm": {name}, "IncludeItemTypes": {kind}, "Recursive": {"true"}, "Limit": {"20"}})
		var byName []dto.BaseItemDto
		for _, it := range found {
			if it.Type != kind {
				continue
			}
			for scheme, id := range c.ids {
				for k, v := range it.ProviderIDs {
					if strings.EqualFold(k, scheme) && strings.EqualFold(v, id) {
						return it, true
					}
				}
			}
			if (strings.EqualFold(it.Name, name) || strings.EqualFold(it.OriginalTitle, name)) && (c.year == 0 || deref(it.ProductionYear) == c.year) {
				byName = append(byName, it)
			}
		}
		if len(byName) == 1 {
			return byName[0], true
		}
	}
	return dto.BaseItemDto{}, false
}

func (s *Server) seasonOf(r *http.Request, show dto.BaseItemDto, number int) (dto.BaseItemDto, bool) {
	seasons, _ := s.list(r, "/shows/"+show.ID+"/seasons", nil)
	for _, it := range seasons {
		if it.IndexNumber != nil && *it.IndexNumber == number {
			return it, true
		}
	}
	return dto.BaseItemDto{}, false
}
