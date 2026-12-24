package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
)

// TestAdminPagePlaysLibraryItems: the page's API calls go to /admin/api, so
// what plays an NZB file must be registered there, too.
func TestAdminPagePlaysLibraryItems(t *testing.T) {
	app := &serverApp{r: mux.NewRouter()}
	app.registerAdminAPIRoutes()
	var match mux.RouteMatch
	r := httptest.NewRequest(http.MethodGet, "/admin/api/library/items/abc/playback?profileId=p", nil)
	if !app.r.Match(r, &match) || match.Vars["itemID"] != "abc" {
		t.Fatalf("not registered: %v", match.MatchErr)
	}
}
