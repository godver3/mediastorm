package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"novastream/config"
	"novastream/models"
	user_settings "novastream/services/user_settings"
	"novastream/services/users"
)

func TestUserSettingsDefaultsIncludeOperatorClientUI(t *testing.T) {
	manager := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	settings := config.DefaultSettings()
	settings.ClientUI.MenuStyle = models.StringPtr("drawer")
	settings.ClientUI.DetailsLogoScale = models.FloatPtr(1.2)
	if err := manager.Save(settings); err != nil {
		t.Fatal(err)
	}
	h := &UserSettingsHandler{ConfigManager: manager}
	defaults := h.getDefaultsFromGlobal()
	if defaults.ClientUI == nil || *defaults.ClientUI.MenuStyle != "drawer" || *defaults.ClientUI.DetailsLogoScale != 1.2 {
		t.Fatalf("operator clientUI defaults missing: %#v", defaults.ClientUI)
	}
	if _, ok := SettingsSchema["clientUI"]; !ok {
		t.Fatal("admin schema should expose the clientUI section")
	}
}

// HTTP round trip: operator default inherits into a profile with no clientUI,
// a profile PUT overrides it and reads back, and an over-long string is a 400.
func TestUserSettingsClientUIHTTPRoundTrip(t *testing.T) {
	dir := t.TempDir()
	manager := config.NewManager(filepath.Join(dir, "settings.json"))
	global := config.DefaultSettings()
	global.ClientUI.ShowClock = models.BoolPtr(false)
	global.ClientUI.MenuStyle = models.StringPtr("drawer")
	if err := manager.Save(global); err != nil {
		t.Fatal(err)
	}
	profiles, err := users.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := profiles.CreateForAccount(models.MasterAccountID, "Fixture")
	if err != nil {
		t.Fatal(err)
	}
	prefs, err := user_settings.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	api := NewUserSettingsHandler(prefs, profiles, manager)
	do := func(method, body string) *httptest.ResponseRecorder {
		r := withAccount(httptest.NewRequest(method, "/api/users/"+profile.ID+"/settings", strings.NewReader(body)), models.MasterAccountID, true)
		r = mux.SetURLVars(r, map[string]string{"userID": profile.ID})
		w := httptest.NewRecorder()
		if method == http.MethodGet {
			api.GetSettings(w, r)
		} else {
			api.PutSettings(w, r)
		}
		return w
	}
	get := func() models.UserSettings {
		w := do(http.MethodGet, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET: %d %s", w.Code, w.Body.String())
		}
		var s models.UserSettings
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	inherited := get()
	if inherited.ClientUI == nil || inherited.ClientUI.MenuStyle == nil || *inherited.ClientUI.MenuStyle != "drawer" ||
		inherited.ClientUI.ShowClock == nil || *inherited.ClientUI.ShowClock {
		t.Fatalf("operator clientUI not inherited: %#v", inherited.ClientUI)
	}

	inherited.ClientUI.ShowClock = models.BoolPtr(true)
	inherited.ClientUI.HomeLogoScale = models.FloatPtr(1.3)
	order := []string{"search", "home", "live", "settings"}
	inherited.ClientUI.NavigationTabOrder = &order
	body, _ := json.Marshal(inherited)
	if w := do(http.MethodPut, string(body)); w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	got := get().ClientUI
	if got == nil || !*got.ShowClock || *got.HomeLogoScale != 1.3 || got.NavigationTabOrder == nil ||
		strings.Join(*got.NavigationTabOrder, ",") != "search,home,live,settings" || *got.MenuStyle != "drawer" {
		t.Fatalf("profile clientUI did not round-trip: %#v", got)
	}

	if w := do(http.MethodPut, `{"clientUI":{"menuStyle":"`+strings.Repeat("x", 65)+`"}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("65-char string: want 400, got %d %s", w.Code, w.Body.String())
	}
	if w := do(http.MethodPut, `{"clientUI":{"menuStyle":"`+strings.Repeat("x", 64)+`"}}`); w.Code != http.StatusOK {
		t.Fatalf("64-char string: want 200, got %d %s", w.Code, w.Body.String())
	}
}
