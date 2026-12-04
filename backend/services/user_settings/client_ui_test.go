package user_settings

import (
	"testing"

	"novastream/models"
)

func TestClientUIUpdateNormalizesAndPersists(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	in := models.UserSettings{ClientUI: &models.ClientUISettings{
		HomeLogoScale:     models.FloatPtr(4),
		AutoSwitchSources: models.BoolPtr(false),
		MenuStyle:         models.StringPtr(" "),
	}}
	if err := svc.Update("cui-user", in); err != nil {
		t.Fatal(err)
	}
	if in.ClientUI.MenuStyle == nil {
		t.Fatal("Update mutated the caller's ClientUI")
	}
	got, err := svc.Get("cui-user")
	if err != nil || got == nil || got.ClientUI == nil {
		t.Fatalf("expected stored clientUI, got %#v err=%v", got, err)
	}
	if *got.ClientUI.HomeLogoScale != 1.5 || got.ClientUI.AutoSwitchSources == nil || *got.ClientUI.AutoSwitchSources || got.ClientUI.MenuStyle != nil {
		t.Fatalf("unexpected stored clientUI %#v", got.ClientUI)
	}

	// Reload from disk.
	svc2, err := NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := svc2.Get("cui-user"); again == nil || again.ClientUI == nil || *again.ClientUI.HomeLogoScale != 1.5 {
		t.Fatalf("clientUI not persisted: %#v", again)
	}
}

func TestClientUIExplicitFalseIsAnOverride(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Update("cui-only", models.UserSettings{ClientUI: &models.ClientUISettings{ShowClock: models.BoolPtr(false)}}); err != nil {
		t.Fatal(err)
	}
	if !svc.HasOverrides("cui-only") {
		t.Fatal("explicit clientUI false should be kept as an override")
	}
}

func TestClientUIInheritsOperatorDefaults(t *testing.T) {
	svc, err := NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defaults := models.DefaultUserSettings()
	defaults.ClientUI = &models.ClientUISettings{
		MenuStyle:     models.StringPtr("drawer"),
		ShowClock:     models.BoolPtr(true),
		HomeLogoScale: models.FloatPtr(0.9),
	}
	if err := svc.Update("cui-profile", models.UserSettings{ClientUI: &models.ClientUISettings{ShowClock: models.BoolPtr(false)}}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetWithDefaults("cui-profile", defaults)
	if err != nil {
		t.Fatal(err)
	}
	c := got.ClientUI
	if c == nil || *c.ShowClock || *c.MenuStyle != "drawer" || *c.HomeLogoScale != 0.9 {
		t.Fatalf("unexpected resolved clientUI %#v", c)
	}

	// A profile with no stored settings gets the operator defaults verbatim.
	got, err = svc.GetWithDefaults("no-overrides", defaults)
	if err != nil {
		t.Fatal(err)
	}
	if got.ClientUI == nil || *got.ClientUI.MenuStyle != "drawer" {
		t.Fatalf("expected defaults for empty profile, got %#v", got.ClientUI)
	}
}
