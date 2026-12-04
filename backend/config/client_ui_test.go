package config

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func cuiStr(s string) *string      { return &s }
func cuiBool(b bool) *bool         { return &b }
func cuiFloat(f float64) *float64  { return &f }
func cuiList(v []string) *[]string { return &v }

func TestClientUIRoundTrip(t *testing.T) {
	in := ClientUISettings{
		NavigationTabOrder: cuiList([]string{"home", "search"}),
		MenuStyle:          cuiStr("rail"),
		AutoSwitchSources:  cuiBool(false),
		HomeLogoScale:      cuiFloat(1.25),
		ShelfStyles:        &map[string]string{"trending": "wide"},
		LiveGuidePreview:   cuiStr("large"),
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"autoSwitchSources":false`) || strings.Contains(string(raw), "showClock") {
		t.Fatalf("unexpected json %s", raw)
	}
	var out ClientUISettings
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip mismatch: %+v vs %+v", in, out)
	}
}

func TestClientUIWithDefaults(t *testing.T) {
	defaults := &ClientUISettings{MenuStyle: cuiStr("drawer"), ShowClock: cuiBool(true), HomeLogoScale: cuiFloat(0.8)}
	profile := &ClientUISettings{MenuStyle: cuiStr("rail"), ShowClock: cuiBool(false)}
	got := profile.WithDefaults(defaults)
	if *got.MenuStyle != "rail" || *got.ShowClock || *got.HomeLogoScale != 0.8 {
		t.Fatalf("unexpected merge %+v", got)
	}
	*got.HomeLogoScale = 1.2
	if *defaults.HomeLogoScale != 0.8 {
		t.Fatal("WithDefaults aliased defaults")
	}
	var nilProfile *ClientUISettings
	if nilProfile.WithDefaults(nil) != nil {
		t.Fatal("empty merge should be nil")
	}
	if got := nilProfile.WithDefaults(defaults); *got.MenuStyle != "drawer" {
		t.Fatal("nil profile should inherit defaults")
	}
}

func TestClientUIValidate(t *testing.T) {
	long := strings.Repeat("x", 65)
	bad := []ClientUISettings{
		{MenuStyle: cuiStr(long)},
		{NavigationTabOrder: cuiList(make([]string, 65))},
		{DetailsButtonsInMore: cuiList([]string{long})},
		{StyleCardSizes: &map[string]string{"a": long}},
	}
	for i, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
	ok := ClientUISettings{MenuStyle: cuiStr(strings.Repeat("x", 64)), HomeLogoScale: cuiFloat(3)}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestClientUINormalize(t *testing.T) {
	c := ClientUISettings{
		HomeLogoScale:      cuiFloat(3),
		DetailsLogoScale:   cuiFloat(0.1),
		MenuStyle:          cuiStr("  "),
		CardText:           cuiStr(strings.Repeat("y", 80)),
		NavigationTabOrder: cuiList(append([]string{" ", "home"}, make([]string, 100)...)),
	}
	c.Normalize()
	if *c.HomeLogoScale != 1.5 || *c.DetailsLogoScale != 0.5 {
		t.Fatalf("scales not clamped: %v %v", *c.HomeLogoScale, *c.DetailsLogoScale)
	}
	if c.MenuStyle != nil {
		t.Fatal("blank string should become nil")
	}
	if len(*c.CardText) != 64 {
		t.Fatal("string not truncated")
	}
	if !reflect.DeepEqual(*c.NavigationTabOrder, []string{"home"}) {
		t.Fatalf("list not cleaned: %v", *c.NavigationTabOrder)
	}
	zero := ClientUISettings{HomeLogoScale: cuiFloat(0)}
	zero.Normalize()
	if zero.HomeLogoScale != nil {
		t.Fatal("zero scale should inherit")
	}
}

func TestClientUIPersistsInGlobalSettings(t *testing.T) {
	m := NewManager(filepath.Join(t.TempDir(), "settings.json"))
	s := DefaultSettings()
	s.ClientUI.HomeLogoScale = cuiFloat(9)
	s.ClientUI.ShowClock = cuiBool(true)
	if err := m.Save(s); err != nil {
		t.Fatal(err)
	}
	got, err := m.Load()
	if err != nil {
		t.Fatal(err)
	}
	if *got.ClientUI.HomeLogoScale != 1.5 || !*got.ClientUI.ShowClock {
		t.Fatalf("unexpected persisted clientUI %+v", got.ClientUI)
	}
}
