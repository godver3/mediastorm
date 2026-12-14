package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/gorilla/mux"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/models"
	"novastream/services/livelineup"
)

// maxLineupBody bounds a saved lineup (a level's overrides, not the catalog).
const maxLineupBody = 8 << 20

const (
	// maxLineupCategoryChannels bounds one category's channel list in the editor.
	maxLineupCategoryChannels = 5000
	maxLineupSearchChannels   = 300
)

type lineupUsers interface {
	List() []models.User
	Get(id string) (models.User, bool)
}

type lineupAccounts interface {
	List() []models.Account
	Get(id string) (models.Account, bool)
}

// LiveLineupHandler serves the Live TV lineup editor: the administrator edits
// the server lineup, any household and any profile, and decides what each
// household may use; a household edits its own lineup and its profiles'.
type LiveLineupHandler struct {
	Live     *LiveHandler
	Lineups  *livelineup.Service
	Config   *config.Manager
	Users    lineupUsers
	Accounts lineupAccounts
}

// RegisterLiveLineup registers the page and its API under /admin and
// /account. Every signed-in account reaches them; what it may read and change
// is decided per scope in the handler. Assigning sources to households is the
// administrator's alone.
func (h *AdminUIHandler) RegisterLiveLineup(r *mux.Router, ll *LiveLineupHandler) {
	for _, prefix := range []string{"/admin", "/account"} {
		r.HandleFunc(prefix+"/live-lineup", h.RequireAuth(h.LiveLineupPage)).Methods(http.MethodGet)
		api := prefix + "/api/live-lineup"
		r.HandleFunc(api, h.RequireAuth(ll.Get)).Methods(http.MethodGet)
		r.HandleFunc(api, h.RequireAuth(ll.Put)).Methods(http.MethodPut)
		r.HandleFunc(api, h.RequireAuth(ll.Reset)).Methods(http.MethodDelete)
		r.HandleFunc(api+"/channels", h.RequireAuth(ll.Channels)).Methods(http.MethodGet)
		if prefix == "/admin" {
			r.HandleFunc(api+"/source-access", h.RequireMasterAuth(ll.SourceAccess)).Methods(http.MethodPut)
		}
	}
}

// LiveLineupPage renders the lineup editor.
func (h *AdminUIHandler) LiveLineupPage(w http.ResponseWriter, r *http.Request) {
	master, account, base, username := h.getPageRoleInfo(r)
	data := AdminPageData{CurrentPath: base + "/live-lineup", BasePath: base, ServerBasePath: h.serverBasePath,
		IsAdmin: master, AccountID: account, Username: username, Users: h.getScopedUsers(master, account),
		Version: GetBackendVersion(), BuildID: GetBackendBuildID()}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if h.liveLineupTemplate == nil {
		http.Error(w, "Live TV lineup page unavailable", http.StatusInternalServerError)
		return
	}
	if err := h.liveLineupTemplate.ExecuteTemplate(w, "base", data); err != nil {
		log.Printf("[live-lineup] template error: %v", err)
		http.Error(w, "Unable to render the Live TV lineup", http.StatusInternalServerError)
	}
}

// lineupScope is a request's scope after the caller's right to it is checked.
type lineupScope struct {
	livelineup.Scope
	// accountID is the household the scope belongs to ("" for the server).
	accountID string
	name      string
	master    bool
}

type lineupError struct {
	status  int
	message string
}

func (e *lineupError) Error() string { return e.message }

func lineupFail(status int, message string) error {
	return &lineupError{status: status, message: message}
}

func writeLineupError(w http.ResponseWriter, err error) {
	var failure *lineupError
	switch {
	case errors.As(err, &failure):
		writeJSONError(w, failure.message, failure.status)
	case errors.Is(err, livelineup.ErrInvalid):
		writeJSONError(w, err.Error(), http.StatusBadRequest)
	default:
		log.Printf("[live-lineup] %v", err)
		writeJSONError(w, "The Live TV lineup is unavailable right now", http.StatusInternalServerError)
	}
}

func writeLineupJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// resolveScope checks that the caller may work on the scope it names. With
// no scope the administrator gets the server lineup and a household its own.
// A household naming someone else's scope gets the same answer as for one
// that does not exist.
func (h *LiveLineupHandler) resolveScope(r *http.Request, scopeType, scopeID string) (lineupScope, error) {
	master := auth.IsMaster(r)
	own := auth.GetAccountID(r)
	scopeType, scopeID = strings.TrimSpace(scopeType), strings.TrimSpace(scopeID)
	if scopeType == "" {
		if master {
			scopeType = livelineup.ScopeServer
		} else {
			scopeType, scopeID = livelineup.ScopeAccount, own
		}
	}
	notFound := lineupFail(http.StatusNotFound, "Lineup not found")
	switch scopeType {
	case livelineup.ScopeServer:
		if !master {
			return lineupScope{}, lineupFail(http.StatusForbidden, "Only the administrator can edit the server lineup")
		}
		return lineupScope{Scope: livelineup.Scope{Type: livelineup.ScopeServer}, name: "Server", master: master}, nil
	case livelineup.ScopeAccount:
		account, ok := h.Accounts.Get(scopeID)
		if !ok || (!master && account.ID != own) {
			return lineupScope{}, notFound
		}
		return lineupScope{Scope: livelineup.Scope{Type: livelineup.ScopeAccount, ID: account.ID},
			accountID: account.ID, name: account.Username, master: master}, nil
	case livelineup.ScopeProfile:
		profile, ok := h.Users.Get(scopeID)
		if !ok || (!master && profile.AccountID != own) {
			return lineupScope{}, notFound
		}
		if profile.IsKidsProfile {
			return lineupScope{}, lineupFail(http.StatusBadRequest, "Kids profiles have no Live TV")
		}
		return lineupScope{Scope: livelineup.Scope{Type: livelineup.ScopeProfile, ID: profile.ID},
			accountID: profile.AccountID, name: profile.Name, master: master}, nil
	}
	return lineupScope{}, lineupFail(http.StatusBadRequest, "Unknown lineup scope")
}

// lineupCatalogSource is one source the scope's editor lists.
type lineupCatalogSource struct {
	source  resolvedM3USource
	filter  config.LiveTVFilterSettings
	granted bool
}

// catalogSources lists the sources a scope's lineup is about: every source
// for the server, a household's sources for the household (the administrator
// also sees the ones it has not been given, marked not granted) and a
// profile's own resolved sources for a profile.
func (h *LiveLineupHandler) catalogSources(settings config.Settings, scope lineupScope) []lineupCatalogSource {
	var resolved models.ResolvedLiveSource
	var granted map[string]bool
	switch scope.Type {
	case livelineup.ScopeProfile:
		resolved = h.Live.resolveProfileLiveSourceForID(scope.ID, settings)
	case livelineup.ScopeAccount:
		household := globalResolvedLiveSource(config.FilterLiveSettingsForAccount(settings, scope.accountID))
		granted = make(map[string]bool)
		for _, source := range resolvedLiveSources(household) {
			granted[source.ID] = true
		}
		resolved = household
		if scope.master {
			resolved = globalResolvedLiveSource(settings)
		}
	default:
		resolved = globalResolvedLiveSource(settings)
	}
	fallback := config.LiveTVFilterSettings{EnabledCategories: resolved.EnabledCategories, MaxChannels: resolved.MaxChannels}
	sources := resolvedLiveSources(resolved)
	out := make([]lineupCatalogSource, 0, len(sources))
	for _, source := range sources {
		entry := lineupCatalogSource{source: source, filter: fallback, granted: granted == nil || granted[source.ID]}
		if source.HasFilterOverride {
			entry.filter = source.Filter
		}
		out = append(out, entry)
	}
	return out
}

// fetchLiveSourceChannels loads one source's channels through the same
// caches as the channel list the apps use.
func (h *LiveHandler) fetchLiveSourceChannels(ctx context.Context, source resolvedM3USource) ([]LiveChannel, error) {
	switch source.Mode {
	case "xtream":
		return h.fetchXtreamChannels(ctx, source.XtreamHost, source.XtreamUsername, source.XtreamPassword, source.ProxyURL)
	case "stremio":
		return h.fetchStremioChannels(ctx, source.ManifestURL, source.ProxyURL)
	case "stalker":
		return fetchStalkerChannels(ctx, stalkerConfigFromResolvedSource(source))
	}
	contents, err := h.fetchPlaylistContents(ctx, source.PlaylistURL, source.ProxyURL)
	if err != nil {
		return nil, err
	}
	return h.parsedPlaylists.parse(contents), nil
}

// catalogChannels fetches the channels of the scope's usable sources, after
// each source's import filter. Sources not granted are not contacted.
func (h *LiveLineupHandler) catalogChannels(ctx context.Context, sources []lineupCatalogSource) []liveSourceFetch {
	resolved := make([]resolvedM3USource, len(sources))
	for i, entry := range sources {
		resolved[i] = entry.source
	}
	fetched := fetchLiveSourcesConcurrently(ctx, resolved, func(source resolvedM3USource) bool {
		for _, entry := range sources {
			if entry.source.ID == source.ID {
				return !entry.granted
			}
		}
		return true
	}, func(ctx context.Context, source resolvedM3USource) liveSourceFetch {
		channels, err := h.Live.fetchLiveSourceChannels(ctx, source)
		return liveSourceFetch{channels: channels, err: err, stalkerTotal: -1}
	})
	for i := range fetched {
		if fetched[i].err == nil && !fetched[i].skipped {
			fetched[i].channels = filterChannelsByEnabledCategories(fetched[i].channels, sources[i].filter.EnabledCategories)
		}
	}
	return fetched
}

type lineupCategoryInfo struct {
	Name     string `json:"name"`
	Channels int    `json:"channels"`
}

// lineupSourceAccess is which households may use a source. Everyone means
// the source has no assignment and every household, present and future, has it.
type lineupSourceAccess struct {
	Everyone bool     `json:"everyone"`
	Accounts []string `json:"accounts"`
}

type lineupSourceInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Mode     string `json:"mode"`
	Error    string `json:"error,omitempty"`
	Granted  bool   `json:"granted"`
	Channels int    `json:"channels"`
	// ImportFilter is how many categories the source's own filter (source
	// settings) lets through; 0 means it imports every category.
	ImportFilter int                  `json:"importFilter,omitempty"`
	Categories   []lineupCategoryInfo `json:"categories"`
	Access       *lineupSourceAccess  `json:"access,omitempty"`
}

type lineupProfileInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Kids       bool   `json:"kids"`
	Customised bool   `json:"customised"`
}

type lineupAccountInfo struct {
	ID         string              `json:"id"`
	Name       string              `json:"name"`
	IsMaster   bool                `json:"isMaster"`
	Customised bool                `json:"customised"`
	Profiles   []lineupProfileInfo `json:"profiles"`
}

type lineupPayload struct {
	Scope     livelineup.Scope `json:"scope"`
	ScopeName string           `json:"scopeName"`
	// AccountID is the household the scope belongs to ("" for the server).
	AccountID string `json:"accountId,omitempty"`
	IsMaster  bool   `json:"isMaster"`
	// RequireAssignment: sources without an assignment reach no household.
	RequireAssignment bool                 `json:"requireAssignment"`
	ServerCustomised  bool                 `json:"serverCustomised"`
	Sources           []lineupSourceInfo   `json:"sources"`
	Parent            *livelineup.Document `json:"parent"`
	Own               *livelineup.Document `json:"own"`
	Accounts          []lineupAccountInfo  `json:"accounts"`
}

// scopeDocuments returns what the scope stores, what it inherits and the
// rules deciding what its household may use, plus the check for sources the
// caller may see. For a household caller, own and inherited are restricted
// to what it may see.
func (h *LiveLineupHandler) scopeDocuments(ctx context.Context, scope lineupScope, sources []lineupCatalogSource) (own, inherited, access *livelineup.Document, sourceAllowed func(string) bool, err error) {
	if own, err = h.Lineups.Get(ctx, scope.Scope); err != nil {
		return
	}
	if inherited, err = h.Lineups.Inherited(ctx, scope.Scope, scope.accountID); err != nil {
		return
	}
	if access, err = h.Lineups.AccessRules(ctx, scope.accountID); err != nil {
		return
	}
	usable := make(map[string]bool, len(sources))
	for _, entry := range sources {
		if entry.granted {
			usable[entry.source.ID] = true
		}
	}
	sourceAllowed = func(id string) bool { return usable[id] }
	return
}

// Get returns everything the editor needs for one scope.
func (h *LiveLineupHandler) Get(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, r.URL.Query().Get("scope"), r.URL.Query().Get("id"))
	if err != nil {
		writeLineupError(w, err)
		return
	}
	settings, err := h.Config.Load()
	if err != nil {
		writeLineupError(w, err)
		return
	}
	sources := h.catalogSources(settings, scope)
	own, inherited, access, sourceAllowed, err := h.scopeDocuments(r.Context(), scope, sources)
	if err != nil {
		writeLineupError(w, err)
		return
	}
	if !scope.master {
		own = livelineup.Restrict(own, access, sourceAllowed)
		inherited = livelineup.Restrict(inherited, access, sourceAllowed)
	}

	payload := lineupPayload{
		Scope: scope.Scope, ScopeName: scope.name, AccountID: scope.accountID, IsMaster: scope.master,
		Sources: make([]lineupSourceInfo, 0, len(sources)), Parent: inherited, Own: own,
	}
	if scope.master {
		payload.RequireAssignment = settings.Live.RequireAccountAssignment
	}
	assignments := sourceAssignments(settings)
	fetched := h.catalogChannels(r.Context(), sources)
	for i, entry := range sources {
		info := lineupSourceInfo{ID: entry.source.ID, Name: entry.source.Name, Mode: entry.source.Mode,
			Granted: entry.granted, Categories: []lineupCategoryInfo{}}
		if scope.master && scope.Type != livelineup.ScopeProfile {
			info.Access = sourceAccessInfo(assignments[entry.source.ID], settings.Live.RequireAccountAssignment)
		}
		info.ImportFilter = len(entry.filter.EnabledCategories)
		result := fetched[i]
		switch {
		case result.skipped:
		case result.err != nil:
			log.Printf("[live-lineup] source %q: %v", entry.source.ID, result.err)
			info.Error = "This source could not be loaded. Its settings are kept; try again shortly."
		default:
			var counts categoryCounter
			uncategorised := 0
			for _, channel := range result.channels {
				if !scope.master && access.ChannelBlocked(entry.source.ID, channel.Group, channel.ID) {
					continue
				}
				info.Channels++
				if channel.Group == "" {
					uncategorised++
					continue
				}
				counts.add(channel.Group, 1)
			}
			for _, category := range counts.infos() {
				info.Categories = append(info.Categories, lineupCategoryInfo{Name: category.Name, Channels: category.ChannelCount})
			}
			if uncategorised > 0 {
				info.Categories = append(info.Categories, lineupCategoryInfo{Name: "", Channels: uncategorised})
			}
		}
		payload.Sources = append(payload.Sources, info)
	}
	if payload.Accounts, payload.ServerCustomised, err = h.scopeChoices(r.Context(), scope, auth.GetAccountID(r)); err != nil {
		writeLineupError(w, err)
		return
	}
	writeLineupJSON(w, payload)
}
