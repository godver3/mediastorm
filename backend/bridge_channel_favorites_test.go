package main

import (
	"reflect"
	"testing"

	"novastream/models"
	user_settings "novastream/services/user_settings"
)

// The bridge's channel favourites are the profile's Live TV favourites;
// changing one keeps the rest of the profile's settings.
func TestBridgeChannelFavorites(t *testing.T) {
	service, err := user_settings.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stored := models.UserSettings{}
	stored.LiveTV.HiddenChannels = []string{"hidden"}
	stored.LiveTV.FavoriteChannels = []string{"a"}
	if err := service.Update("p1", stored); err != nil {
		t.Fatal(err)
	}
	list, set := bridgeChannelFavorites(service), bridgeSetChannelFavorite(service)
	if err := set("p1", "b", true); err != nil {
		t.Fatal(err)
	}
	if err := set("p1", "b", true); err != nil { // twice: still once
		t.Fatal(err)
	}
	if err := set("p1", "a", false); err != nil {
		t.Fatal(err)
	}
	if got := list("p1"); !reflect.DeepEqual(got, []string{"b"}) {
		t.Fatalf("favourites = %v", got)
	}
	if saved, _ := service.Get("p1"); saved == nil || !reflect.DeepEqual(saved.LiveTV.HiddenChannels, []string{"hidden"}) {
		t.Fatalf("other settings lost: %+v", saved)
	}
	// A profile without settings gets its first favourite.
	if err := set("p2", "c", true); err != nil {
		t.Fatal(err)
	}
	if got := list("p2"); !reflect.DeepEqual(got, []string{"c"}) {
		t.Fatalf("new profile favourites = %v", got)
	}
	if bridgeChannelFavorites(nil) != nil || bridgeSetChannelFavorite(nil) != nil {
		t.Fatal("no settings service: no favourites")
	}
}
