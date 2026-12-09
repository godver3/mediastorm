package sports

import (
	"novastream/models"
	"testing"
	"time"
)

func TestCircuitAssociationByProviderCircuit(t *testing.T) {
	for _, year := range []int{2026, 2027} {
		event := models.SportsEvent{League: "f1", Title: "Any Sponsor Italian Grand Prix", StartTime: time.Date(year, 9, 6, 0, 0, 0, 0, time.UTC)}
		attachRaceCircuit(&event, "615", "Autodromo Nazionale Monza")
		if event.Circuit == nil || event.Circuit.ID != "it-1922" || len(event.Circuit.Coordinates) < 3 {
			t.Fatal("verified Monza map missing", year)
		}
	}
	for _, c := range []struct{ league, id, name string }{
		{"f1", "602", "Sepang International Circuit"},  // venue without geometry
		{"f1", "615", "Some Other Circuit"},            // reused provider ID
		{"f1", "", ""},                                 // no circuit supplied
		{"nascar", "615", "Autodromo Nazionale Monza"}, // other series
	} {
		changed := models.SportsEvent{League: c.league}
		attachRaceCircuit(&changed, c.id, c.name)
		if changed.Circuit != nil {
			t.Fatal("unverified event received a map", c)
		}
	}
	for id, link := range espnCircuitLinks {
		if referenceCircuits[link.circuit] == nil {
			t.Fatal("link without geometry", id, link.circuit)
		}
	}
}
