package livelineup

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func parse(t *testing.T, raw string) *Document {
	t.Helper()
	var doc Document
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	return &doc
}

func TestNearestLevelWinsAndRemovingAnOverrideFollowsTheParent(t *testing.T) {
	server := parse(t, `{"sources":{"s":{"categories":{
		"News":{"enabled":false},
		"Sports":{"name":"Sport"}}}}}`)
	account := parse(t, `{"sources":{"s":{"categories":{
		"News":{"enabled":true,"name":"Headlines"}}}}}`)

	view := Compile(MergeChain(server, account), ModeFull).Source("s")
	news := view.Category("News")
	if !news.Visible || news.Name != "Headlines" {
		t.Fatalf("household override should win: %+v", news)
	}
	if sports := view.Category("Sports"); !sports.Visible || sports.Name != "Sport" {
		t.Fatalf("untouched category should follow the server: %+v", sports)
	}

	// Removing the household's override returns the category to the server's setting.
	delete(account.Sources["s"].Categories, "News")
	if news := Compile(MergeChain(server, account), ModeFull).Source("s").Category("News"); news.Visible {
		t.Fatalf("category should be hidden again as the server set it: %+v", news)
	}
}

func TestLevelBaseReplacesWhatParentsSayAboutUntouchedCategories(t *testing.T) {
	server := parse(t, `{"sources":{"s":{"newCategories":false,"categories":{"News":{"enabled":true},"Sports":{"enabled":true}}}}}`)
	// The household starts from "everything hidden" and only turns Kids on.
	account := parse(t, `{"sources":{"s":{"newCategories":false,"categories":{"Kids":{"enabled":true}}}}}`)
	view := Compile(MergeChain(server, account), ModeFull).Source("s")
	for name, want := range map[string]bool{"Kids": true, "News": false, "Sports": false, "Brand new": false} {
		if got := view.Category(name).Visible; got != want {
			t.Errorf("%s visible = %v, want %v", name, got, want)
		}
	}
	// Without the household base, the server's choices show through.
	view = Compile(MergeChain(server, parse(t, `{"sources":{"s":{"categories":{"Kids":{"enabled":true}}}}}`)), ModeFull).Source("s")
	for name, want := range map[string]bool{"Kids": true, "News": true, "Brand new": false} {
		if got := view.Category(name).Visible; got != want {
			t.Errorf("without base: %s visible = %v, want %v", name, got, want)
		}
	}
}

func TestBlockedItemsStayBlockedWhateverLowerLevelsPrefer(t *testing.T) {
	server := parse(t, `{"sources":{"s":{"categories":{
		"Adult":{"access":"block"},
		"Movies":{"channels":{"c9":{"access":"block"}}}}}}}`)
	account := parse(t, `{"sources":{"s":{"categories":{
		"Adult":{"enabled":true},
		"Movies":{"channels":{"c9":{"enabled":true}}}}}}}`)
	profile := parse(t, `{"sources":{"s":{"categories":{"Adult":{"enabled":true}}}}}`)
	for _, mode := range []Mode{ModeFull, ModeAccess} {
		view := Compile(MergeChain(server, account, profile), mode).Source("s")
		if view.Category("Adult").Visible {
			t.Errorf("mode %d: a blocked category must not be visible", mode)
		}
		if visible, _ := view.Category("Movies").Channel("c9"); visible {
			t.Errorf("mode %d: a blocked channel must not be visible", mode)
		}
		if visible, _ := view.Category("Movies").Channel("c1"); !visible {
			t.Errorf("mode %d: other channels of the category stay visible", mode)
		}
	}
}

func TestHouseholdExceptionToAServerBlock(t *testing.T) {
	server := parse(t, `{"sources":{"s":{"defaultAccess":"block","categories":{"News":{"access":"allow"}}}}}`)
	granted := parse(t, `{"sources":{"s":{"categories":{"Sports":{"access":"allow"}}}}}`)
	view := Compile(MergeChain(server, granted), ModeAccess).Source("s")
	for name, want := range map[string]bool{"News": true, "Sports": true, "Movies": false} {
		if got := view.Category(name).Visible; got != want {
			t.Errorf("%s visible = %v, want %v", name, got, want)
		}
	}
	// A household base of "blocked" also overrides the server's allow.
	locked := parse(t, `{"sources":{"s":{"defaultAccess":"block","categories":{"Sports":{"access":"allow"}}}}}`)
	view = Compile(MergeChain(server, locked), ModeAccess).Source("s")
	if view.Category("News").Visible || !view.Category("Sports").Visible {
		t.Fatalf("household base should replace the server's per-category access")
	}
}

func TestAccessModeIgnoresPreferences(t *testing.T) {
	doc := parse(t, `{"sources":{"s":{"categories":{
		"News":{"enabled":false,"name":"Headlines","channels":{"c1":{"enabled":false,"name":"One"}}},
		"Adult":{"access":"block"}}}}}`)
	view := Compile(doc, ModeAccess).Source("s")
	news := view.Category("News")
	if !news.Visible || news.Name != "News" {
		t.Fatalf("a hidden, renamed category stays usable under its own name: %+v", news)
	}
	if visible, name := news.Channel("c1"); !visible || name != "" {
		t.Fatalf("a hidden channel stays usable: visible=%v name=%q", visible, name)
	}
	if Compile(parse(t, `{"sources":{"s":{"categories":{"News":{"enabled":false}}}}}`), ModeAccess) != nil {
		t.Fatal("a lineup without access rules has no effect on permission checks")
	}
}

func TestCategoryOrderFoldsOverParentAndRanksByDisplayName(t *testing.T) {
	server := parse(t, `{"categoryOrder":[{"source":"s","name":"A"},{"source":"s","name":"B"},{"source":"s","name":"C"}]}`)
	account := parse(t, `{"categoryOrder":[{"source":"s","name":"C"}],
		"sources":{"s":{"categories":{"C":{"name":"Zed"}}}}}`)
	merged := MergeChain(server, account)
	want := []CategoryRef{{"s", "C"}, {"s", "A"}, {"s", "B"}}
	if !reflect.DeepEqual(merged.CategoryOrder, want) {
		t.Fatalf("order = %v, want %v", merged.CategoryOrder, want)
	}
	view := Compile(merged, ModeFull)
	if !view.Ordered() || view.Rank("Zed") != 0 || view.Rank("A") != 1 || view.Rank("B") != 2 {
		t.Fatalf("ranks: Zed=%d A=%d B=%d", view.Rank("Zed"), view.Rank("A"), view.Rank("B"))
	}
	if view.Rank("Unlisted") != 3 {
		t.Fatalf("unlisted categories follow the listed ones, got %d", view.Rank("Unlisted"))
	}
}

func TestEmptyLineupCompilesToNothing(t *testing.T) {
	if Compile(MergeChain(nil, &Document{}), ModeFull) != nil {
		t.Fatal("an empty lineup must leave the providers' lists untouched")
	}
	var view *View
	if view.Source("s") != nil || view.Ordered() {
		t.Fatal("a nil view changes nothing")
	}
}

func TestRestrictHidesAccessRulesAndBlockedItems(t *testing.T) {
	server := parse(t, `{"sources":{
		"s":{"defaultAccess":"allow","categories":{
			"Adult":{"access":"block","name":"Secret name"},
			"Movies":{"name":"Films","order":["c1","c9"],"sort":"custom","channels":{"c9":{"access":"block","name":"Hidden"},"c1":{"name":"One"}}}}},
		"other":{"categories":{"Private":{"name":"x"}}}},
		"categoryOrder":[{"source":"s","name":"Adult"},{"source":"s","name":"Movies"},{"source":"other","name":"Private"}]}`)
	allowed := func(id string) bool { return id == "s" }
	got := Restrict(server, server, allowed)
	if got.HasAccessRules() {
		t.Fatal("a household must not see access rules")
	}
	raw, _ := json.Marshal(got)
	for _, secret := range []string{"Adult", "Secret name", "Hidden", "c9", "Private", "other"} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("restricted view leaks %q: %s", secret, raw)
		}
	}
	if name := got.Sources["s"].Categories["Movies"].Name; name == nil || *name != "Films" {
		t.Fatalf("visible overrides are kept: %s", raw)
	}
}

func TestReadmitKeepsWhatTheHouseholdCouldNotSee(t *testing.T) {
	server := parse(t, `{"sources":{"s":{"categories":{"Adult":{"access":"block"}}}}}`)
	stored := parse(t, `{"sources":{
		"s":{"categories":{
			"Sports":{"access":"block","enabled":false},
			"News":{"enabled":false,"name":"Old name"},
			"Movies":{"channels":{"c9":{"access":"block"},"c1":{"enabled":false}}}}},
		"other":{"categories":{"Private":{"enabled":false}}}}}`)
	access := MergeChain(server, stored)
	allowed := func(id string) bool { return id == "s" }

	// The household renames News, un-hides c1, and tries to unblock things.
	incoming := parse(t, `{"sources":{
		"s":{"defaultAccess":"allow","categories":{
			"Sports":{"access":"allow","enabled":true},
			"Adult":{"access":"allow","enabled":true},
			"News":{"name":"Headlines"},
			"Movies":{"channels":{"c9":{"access":"allow","enabled":true}}}}},
		"other":{"categories":{"Private":{"enabled":true}}}}}`)
	if err := incoming.Normalize(false); err != nil {
		t.Fatal(err)
	}
	result := Readmit(stored, incoming, access, allowed)
	if err := result.Normalize(false); err != nil {
		t.Fatal(err)
	}
	source := result.Sources["s"]
	if source.DefaultAccess != "" {
		t.Error("a household cannot set a source's access base")
	}
	if sports := source.Categories["Sports"]; sports == nil || sports.Access != AccessBlock || sports.Enabled == nil || *sports.Enabled {
		t.Errorf("the block on Sports and its stored state must survive: %+v", sports)
	}
	if _, ok := source.Categories["Adult"]; ok {
		t.Error("a household cannot write about a category the server blocks")
	}
	if news := source.Categories["News"]; news == nil || news.Enabled != nil || news.Name == nil || *news.Name != "Headlines" {
		t.Errorf("visible category takes the household's values: %+v", news)
	}
	movies := source.Categories["Movies"]
	if movies == nil || movies.Channels["c9"] == nil || movies.Channels["c9"].Access != AccessBlock || movies.Channels["c9"].Enabled != nil {
		t.Errorf("the channel block must survive untouched: %+v", movies)
	}
	if movies != nil && movies.Channels["c1"] != nil {
		t.Errorf("an override the household removed is removed: %+v", movies.Channels["c1"])
	}
	if private := result.Sources["other"].Categories["Private"]; private.Enabled == nil || *private.Enabled {
		t.Error("entries of a source the household cannot use are kept as stored")
	}

	// What the household sees after saving is exactly what it saved.
	view := Restrict(result, MergeChain(server, result), allowed)
	want := parse(t, `{"sources":{"s":{"categories":{"News":{"name":"Headlines"}}}}}`)
	if !reflect.DeepEqual(view, want) {
		a, _ := json.Marshal(view)
		t.Errorf("round trip = %s", a)
	}
}

func TestNormalize(t *testing.T) {
	doc := parse(t, `{"sources":{"s":{"categories":{
		"Empty":{},
		"News":{"name":"  Headlines  ","sort":"name","order":["x"],"channels":{"c1":{"name":"   "},"c2":{"enabled":false}}}}},
		"gone":{}},
		"categoryOrder":[{"source":"s","name":"News"},{"source":"s","name":"News"}]}`)
	if err := doc.Normalize(false); err != nil {
		t.Fatal(err)
	}
	news := doc.Sources["s"].Categories["News"]
	if *news.Name != "Headlines" || news.Order != nil || len(news.Channels) != 1 {
		t.Fatalf("normalized category: %+v", news)
	}
	if _, ok := doc.Sources["s"].Categories["Empty"]; ok || doc.Sources["gone"] != nil || len(doc.CategoryOrder) != 1 {
		t.Fatalf("entries that change nothing should be dropped: %+v", doc)
	}

	profile := parse(t, `{"sources":{"s":{"defaultAccess":"block","categories":{"News":{"access":"block","channels":{"c1":{"access":"block"}}}}}}}`)
	if err := profile.Normalize(true); err != nil {
		t.Fatal(err)
	}
	if !profile.IsEmpty() {
		t.Fatalf("a profile lineup cannot carry access rules: %+v", profile)
	}

	for _, bad := range []string{
		`{"sources":{"s":{"defaultAccess":"maybe"}}}`,
		`{"sources":{"s":{"categories":{"News":{"sort":"random"}}}}}`,
		`{"sources":{"s":{"categories":{"News":{"name":"` + strings.Repeat("x", MaxNameLength+1) + `"}}}}}`,
	} {
		if err := parse(t, bad).Normalize(false); !errors.Is(err, ErrInvalid) {
			t.Errorf("Normalize(%s) = %v, want ErrInvalid", bad[:40], err)
		}
	}
}

func TestServiceViewsFollowSavesAndResets(t *testing.T) {
	ctx := context.Background()
	service := NewService(nil)
	if view, err := service.View(ctx, "acct", "p1", ModeFull); err != nil || view != nil {
		t.Fatalf("no lineups: view=%v err=%v", view, err)
	}
	server := Scope{Type: ScopeServer}
	if err := service.Save(ctx, server, parse(t, `{"sources":{"s":{"categories":{"News":{"enabled":false}}}}}`), "admin"); err != nil {
		t.Fatal(err)
	}
	profile := Scope{Type: ScopeProfile, ID: "p1"}
	if err := service.Save(ctx, profile, parse(t, `{"sources":{"s":{"categories":{"News":{"enabled":true,"access":"block"}}}}}`), "acct"); err != nil {
		t.Fatal(err)
	}
	visible := func(profileID string) bool {
		view, err := service.View(ctx, "acct", profileID, ModeFull)
		if err != nil {
			t.Fatal(err)
		}
		return view.Source("s").Category("News").Visible
	}
	if !visible("p1") || visible("p2") {
		t.Fatal("the profile's override applies to that profile only")
	}
	if blocked, _ := service.HasAccessRules(ctx); blocked {
		t.Fatal("the access rule on the profile lineup must have been dropped")
	}
	inherited, err := service.Inherited(ctx, profile, "acct")
	if err != nil || inherited.Sources["s"].Categories["News"].Enabled == nil {
		t.Fatalf("a profile inherits the server lineup: %+v %v", inherited, err)
	}
	if err := service.Reset(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if visible("p1") {
		t.Fatal("after a reset the profile follows the server again")
	}
	if err := service.Save(ctx, server, &Document{}, "admin"); err != nil {
		t.Fatal(err)
	}
	if view, _ := service.View(ctx, "acct", "p1", ModeFull); view != nil {
		t.Fatal("saving an empty lineup removes it")
	}
	if err := service.Save(ctx, Scope{Type: "galaxy"}, &Document{}, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown scope: %v", err)
	}
}
