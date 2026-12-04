package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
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

// scopeChoices lists the households and profiles the caller can switch to.
func (h *LiveLineupHandler) scopeChoices(ctx context.Context, scope lineupScope, ownAccountID string) ([]lineupAccountInfo, bool, error) {
	accountDocs, err := h.Lineups.Customised(ctx, livelineup.ScopeAccount)
	if err != nil {
		return nil, false, err
	}
	profileDocs, err := h.Lineups.Customised(ctx, livelineup.ScopeProfile)
	if err != nil {
		return nil, false, err
	}
	serverDocs, err := h.Lineups.Customised(ctx, livelineup.ScopeServer)
	if err != nil {
		return nil, false, err
	}
	// A household is only told about changes it can see: the administrator's
	// rules for it are stored in the same documents.
	visible := func(stored bool, _ livelineup.Scope) (bool, error) { return stored, nil }
	if !scope.master {
		access, err := h.Lineups.AccessRules(ctx, ownAccountID)
		if err != nil {
			return nil, false, err
		}
		visible = func(stored bool, target livelineup.Scope) (bool, error) {
			if !stored {
				return false, nil
			}
			doc, err := h.Lineups.Get(ctx, target)
			if err != nil {
				return false, err
			}
			return !livelineup.Restrict(doc, access, func(string) bool { return true }).IsEmpty(), nil
		}
	}
	profiles := make(map[string][]lineupProfileInfo)
	for _, user := range h.Users.List() {
		if !scope.master && user.AccountID != ownAccountID {
			continue
		}
		customised, err := visible(profileDocs[user.ID], livelineup.Scope{Type: livelineup.ScopeProfile, ID: user.ID})
		if err != nil {
			return nil, false, err
		}
		profiles[user.AccountID] = append(profiles[user.AccountID], lineupProfileInfo{
			ID: user.ID, Name: user.Name, Kids: user.IsKidsProfile, Customised: customised,
		})
	}
	var accounts []lineupAccountInfo
	for _, account := range h.Accounts.List() {
		if !scope.master && account.ID != ownAccountID {
			continue
		}
		list := profiles[account.ID]
		if list == nil {
			list = []lineupProfileInfo{}
		}
		customised, err := visible(accountDocs[account.ID], livelineup.Scope{Type: livelineup.ScopeAccount, ID: account.ID})
		if err != nil {
			return nil, false, err
		}
		accounts = append(accounts, lineupAccountInfo{ID: account.ID, Name: account.Username,
			IsMaster: account.IsMaster, Customised: customised, Profiles: list})
	}
	sort.SliceStable(accounts, func(a, b int) bool {
		if accounts[a].IsMaster != accounts[b].IsMaster {
			return accounts[a].IsMaster
		}
		return strings.ToLower(accounts[a].Name) < strings.ToLower(accounts[b].Name)
	})
	return accounts, scope.master && serverDocs[""], nil
}

type lineupChannelInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Logo   string `json:"logo,omitempty"`
	Group  string `json:"group"`
	Source string `json:"source"`
}

type lineupChannelsPayload struct {
	Channels  []lineupChannelInfo `json:"channels"`
	Total     int                 `json:"total"`
	Truncated bool                `json:"truncated"`
}

// Channels lists the channels of one category (source + category), or the
// channels of every source matching a search (q), as the providers name
// them. The editor applies the lineup itself, from the documents Get returned.
func (h *LiveLineupHandler) Channels(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	scope, err := h.resolveScope(r, query.Get("scope"), query.Get("id"))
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
	sourceID := query.Get("source")
	search := liveSearchKey(query.Get("q"))
	if search == "" {
		if _, named := query["category"]; !named || sourceID == "" {
			writeLineupError(w, lineupFail(http.StatusBadRequest, "Name a source and category, or a search"))
			return
		}
	}
	if sourceID != "" {
		var picked []lineupCatalogSource
		for _, entry := range sources {
			if entry.source.ID == sourceID {
				picked = append(picked, entry)
			}
		}
		sources = picked
	}
	access, err := h.Lineups.AccessRules(r.Context(), scope.accountID)
	if err != nil {
		writeLineupError(w, err)
		return
	}
	category := query.Get("category")
	limit := maxLineupCategoryChannels
	if search != "" {
		limit = maxLineupSearchChannels
	}
	payload := lineupChannelsPayload{Channels: []lineupChannelInfo{}}
	fetched := h.catalogChannels(r.Context(), sources)
	for i, entry := range sources {
		if fetched[i].skipped {
			continue
		}
		if fetched[i].err != nil {
			if len(sources) == 1 {
				log.Printf("[live-lineup] source %q: %v", entry.source.ID, fetched[i].err)
				writeLineupError(w, lineupFail(http.StatusBadGateway, "This source could not be loaded. Try again shortly."))
				return
			}
			continue
		}
		for _, channel := range fetched[i].channels {
			if search != "" {
				if !strings.Contains(liveSearchKey(channel.Name), search) {
					continue
				}
			} else if channel.Group != category {
				continue
			}
			if !scope.master && access.ChannelBlocked(entry.source.ID, channel.Group, channel.ID) {
				continue
			}
			payload.Total++
			if len(payload.Channels) >= limit {
				payload.Truncated = true
				continue
			}
			payload.Channels = append(payload.Channels, lineupChannelInfo{
				ID: channel.ID, Name: channel.Name, Logo: channel.Logo, Group: channel.Group, Source: entry.source.ID,
			})
		}
	}
	writeLineupJSON(w, payload)
}

type lineupSaveRequest struct {
	Scope  livelineup.Scope     `json:"scope"`
	Lineup *livelineup.Document `json:"lineup"`
}

// Put saves one scope's overrides. The administrator's document is stored as
// sent. A household edits a restricted view, so its save keeps what that view
// left out: the access rules and everything about items it cannot see.
func (h *LiveLineupHandler) Put(w http.ResponseWriter, r *http.Request) {
	var request lineupSaveRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxLineupBody)
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeLineupError(w, lineupFail(http.StatusBadRequest, "Invalid lineup"))
		return
	}
	scope, err := h.resolveScope(r, request.Scope.Type, request.Scope.ID)
	if err != nil {
		writeLineupError(w, err)
		return
	}
	if err := h.save(r, scope, request.Lineup); err != nil {
		writeLineupError(w, err)
		return
	}
	writeLineupJSON(w, map[string]bool{"ok": true})
}

// Reset removes everything the scope changes, so it follows its parent again.
// For a household this keeps the administrator's access rules.
func (h *LiveLineupHandler) Reset(w http.ResponseWriter, r *http.Request) {
	scope, err := h.resolveScope(r, r.URL.Query().Get("scope"), r.URL.Query().Get("id"))
	if err != nil {
		writeLineupError(w, err)
		return
	}
	if scope.master && r.URL.Query().Get("keepAccess") != "1" {
		err = h.Lineups.Reset(r.Context(), scope.Scope)
	} else {
		err = h.save(r, scope, &livelineup.Document{})
	}
	if err != nil {
		writeLineupError(w, err)
		return
	}
	writeLineupJSON(w, map[string]bool{"ok": true})
}

func (h *LiveLineupHandler) save(r *http.Request, scope lineupScope, doc *livelineup.Document) error {
	if doc == nil {
		doc = &livelineup.Document{}
	}
	// Validate what was sent before merging it with what is kept.
	if err := doc.Normalize(scope.Type == livelineup.ScopeProfile); err != nil {
		return err
	}
	if !scope.master || r.URL.Query().Get("keepAccess") == "1" {
		settings, err := h.Config.Load()
		if err != nil {
			return err
		}
		stored, _, access, sourceAllowed, err := h.scopeDocuments(r.Context(), scope, h.catalogSources(settings, scope))
		if err != nil {
			return err
		}
		if scope.master {
			// The administrator resetting a household's own choices: every
			// source and item is in view, only the access rules are kept.
			sourceAllowed = func(string) bool { return true }
			access = nil
		}
		doc = livelineup.Readmit(stored, doc, access, sourceAllowed)
	}
	return h.Lineups.Save(r.Context(), scope.Scope, doc, auth.GetAccountID(r))
}

// sourceAssignments maps each resolved source ID to its household assignment
// in settings (nil = not assigned to anyone in particular).
func sourceAssignments(settings config.Settings) map[string]*[]string {
	out := make(map[string]*[]string)
	candidates := settings.Live.Sources
	if len(candidates) == 0 {
		candidates = settings.Live.PlaylistSources
	}
	for _, source := range resolvedLiveSources(globalResolvedLiveSource(settings)) {
		if len(candidates) == 0 {
			out[source.ID] = settings.Live.AllowedAccounts
		} else if source.ConfigIndex < len(candidates) {
			out[source.ID] = candidates[source.ConfigIndex].AllowedAccounts
		}
	}
	return out
}

func sourceAccessInfo(assigned *[]string, required bool) *lineupSourceAccess {
	info := &lineupSourceAccess{Accounts: []string{}}
	if assigned == nil {
		info.Everyone = !required
		return info
	}
	info.Accounts = append(info.Accounts, *assigned...)
	return info
}

type lineupSourceAccessRequest struct {
	Source   string   `json:"source"`
	Everyone bool     `json:"everyone"`
	Accounts []string `json:"accounts"`
}

// SourceAccess sets which households may use a source: everyone (no
// assignment) or the listed ones. It edits the same setting as the source's
// "Allowed accounts" in Settings.
func (h *LiveLineupHandler) SourceAccess(w http.ResponseWriter, r *http.Request) {
	var request lineupSourceAccessRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeLineupError(w, lineupFail(http.StatusBadRequest, "Invalid request"))
		return
	}
	accounts := []string{}
	seen := make(map[string]bool)
	for _, id := range request.Accounts {
		id = strings.TrimSpace(id)
		if _, ok := h.Accounts.Get(id); ok && !seen[id] {
			seen[id] = true
			accounts = append(accounts, id)
		}
	}
	err := h.Config.Update(func(settings *config.Settings) error {
		var assigned *[]string
		if !request.Everyone || settings.Live.RequireAccountAssignment {
			if request.Everyone {
				// "Everyone" cannot be stored while sources must be assigned.
				accounts = accounts[:0]
				for _, account := range h.Accounts.List() {
					accounts = append(accounts, account.ID)
				}
			}
			assigned = &accounts
		}
		named := &settings.Live.Sources
		if len(*named) == 0 {
			named = &settings.Live.PlaylistSources
		}
		for _, source := range resolvedLiveSources(globalResolvedLiveSource(*settings)) {
			if source.ID != request.Source {
				continue
			}
			if len(*named) == 0 {
				settings.Live.AllowedAccounts = assigned
				return nil
			}
			if source.ConfigIndex < len(*named) {
				(*named)[source.ConfigIndex].AllowedAccounts = assigned
				return nil
			}
		}
		return lineupFail(http.StatusNotFound, "Source not found")
	})
	if err != nil {
		writeLineupError(w, err)
		return
	}
	writeLineupJSON(w, map[string]bool{"ok": true})
}
