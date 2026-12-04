package handlers

import (
	"path/filepath"
	"testing"

	"novastream/config"
	"novastream/models"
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
