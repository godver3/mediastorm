package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"novastream/config"
	"novastream/services/debrid"
	"novastream/services/diagnostics"
)

// GetDiagnostics returns the dashboard troubleshooter report: configuration
// and live-state problems that stop users finding or playing content.
func (h *AdminUIHandler) GetDiagnostics(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdminScope(w, r) {
		return
	}
	settings, err := h.configManager.Load()
	if err != nil {
		http.Error(w, "Failed to load settings", http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	in := diagnostics.Input{Settings: settings}
	if h.accountsService != nil {
		in.DefaultPassword = h.accountsService.HasDefaultPassword()
	}
	if h.usersService != nil {
		for _, u := range h.usersService.List() {
			in.Profiles = append(in.Profiles, diagnostics.Profile{
				ID: u.ID, Name: u.Name, IsKids: u.IsKidsProfile,
				KidsMode: u.KidsMode, KidsAllowedLists: len(u.KidsAllowedLists),
			})
		}
	}
	if h.localMediaService != nil {
		if libs, err := h.localMediaService.ListLibraries(ctx); err == nil {
			in.LocalLibraries = len(libs)
		}
	}
	in.Debrid = checkDebridAccounts(ctx, settings)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(diagnostics.Evaluate(in))
}

// checkDebridAccounts fetches live account state for every enabled debrid
// provider with an API key, in parallel.
func checkDebridAccounts(ctx context.Context, settings config.Settings) []diagnostics.DebridAccount {
	type accountInfoProvider interface {
		GetAccountInfo(ctx context.Context) (*debrid.AccountInfo, error)
	}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = []diagnostics.DebridAccount{}
	)
	for _, p := range settings.Streaming.DebridProviders {
		if !p.Enabled || strings.TrimSpace(p.APIKey) == "" {
			continue
		}
		wg.Add(1)
		go func(p config.DebridProviderSettings) {
			defer wg.Done()
			acct := diagnostics.DebridAccount{Name: p.Name}
			if acct.Name == "" {
				acct.Name = p.Provider
			}
			client, err := debrid.NewProviderFromSettings(p)
			if err != nil {
				acct.Error = err.Error()
			} else if infoClient, ok := client.(accountInfoProvider); ok {
				info, err := infoClient.GetAccountInfo(ctx)
				if err != nil {
					acct.Error = err.Error()
				} else {
					acct.PremiumActive = info.PremiumActive
					acct.IsLifetime = info.IsLifetime
					acct.HasExpiry = info.ExpiresAt != nil
					acct.DaysRemaining = info.DaysRemaining
				}
			} else {
				// Provider cannot report account state; don't guess.
				return
			}
			mu.Lock()
			out = append(out, acct)
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	return out
}
