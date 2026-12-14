package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"

	"novastream/config"
	"novastream/internal/auth"
	"novastream/services/livelineup"
)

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
