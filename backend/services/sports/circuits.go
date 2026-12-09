package sports

import (
	_ "embed"
	"encoding/json"
	"math"
	"novastream/models"
	"strings"
)

// Track geometry is not tied to a season. Events are linked through ESPN's own
// circuit ID (stable across seasons), and the provider's circuit name must
// still match so a reused or reassigned ID never draws the wrong track. A new
// venue gets no map until it is added here and to f1-circuits.geojson.
//
//go:embed circuits/f1-circuits.geojson
var circuitGeometry []byte

var referenceCircuits = loadCircuitGeometry(circuitGeometry)
var espnCircuitLinks = map[string]struct{ name, circuit string }{
	"601":  {"Melbourne Grand Prix Circuit", "au-1953"},
	"619":  {"Shanghai International Circuit", "cn-2004"},
	"618":  {"Suzuka International Racing Course", "jp-1962"},
	"603":  {"Bahrain International Circuit", "bh-2002"},
	"4069": {"Jeddah Street Circuit", "sa-2021"},
	"4243": {"Miami International Autodrome", "us-2022"},
	"608":  {"Circuit Gilles-Villeneuve", "ca-1978"},
	"606":  {"Circuit de Monaco", "mc-1929"},
	"5826": {"Circuit de Catalunya", "es-1991"},
	"779":  {"Red Bull Ring", "at-1969"},
	"611":  {"Silverstone Circuit", "gb-1948"},
	"616":  {"Circuit de Spa-Francorchamps", "be-1925"},
	"613":  {"Hungaroring", "hu-1986"},
	"1102": {"Circuit Park Zandvoort", "nl-1948"},
	"615":  {"Autodromo Nazionale Monza", "it-1922"},
	"605":  {"Madring", "es-2026"},
	"607":  {"Baku City Circuit", "az-2016"},
	"740":  {"Marina Bay Street Circuit", "sg-2008"},
	"609":  {"Circuit of the Americas", "us-2012"},
	"782":  {"Autodromo Hermanos Rodriguez", "mx-1962"},
	"617":  {"Autodromo Jose Carlos Pace", "br-1940"},
	"4250": {"Las Vegas Street Circuit", "us-2023"},
	"4211": {"Lusail International Circuit", "qa-2004"},
	"744":  {"Yas Marina Circuit", "ae-2009"},
}

func loadCircuitGeometry(data []byte) map[string]*models.SportsCircuit {
	var collection struct {
		Features []struct {
			Properties struct {
				ID       string `json:"id"`
				Name     string `json:"Name"`
				Location string `json:"Location"`
				Length   int    `json:"length"`
			} `json:"properties"`
			Geometry struct {
				Type        string       `json:"type"`
				Coordinates [][2]float64 `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	circuits := map[string]*models.SportsCircuit{}
	if json.Unmarshal(data, &collection) != nil {
		return circuits
	}
	for _, f := range collection.Features {
		if f.Properties.ID == "" || f.Properties.Name == "" || f.Geometry.Type != "LineString" || len(f.Geometry.Coordinates) < 3 || len(f.Geometry.Coordinates) > 2000 {
			continue
		}
		valid := true
		for _, point := range f.Geometry.Coordinates {
			if math.Abs(point[0]) > 180 || math.Abs(point[1]) > 90 {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		circuits[f.Properties.ID] = &models.SportsCircuit{ID: f.Properties.ID, Name: f.Properties.Name, Location: f.Properties.Location, ReferenceLengthMeters: f.Properties.Length, Coordinates: f.Geometry.Coordinates, SourceURL: "https://github.com/bacinger/f1-circuits/blob/394d8fbe70ef2c0b0c8d23ff7bee61fa09606055/circuits/" + f.Properties.ID + ".geojson", Attribution: "Circuit geometry © 2019–2025 Tomislav Bacinger · MIT"}
	}
	return circuits
}
func attachRaceCircuit(event *models.SportsEvent, espnCircuitID, espnCircuitName string) {
	if event.League != "f1" {
		return
	}
	link, ok := espnCircuitLinks[espnCircuitID]
	if !ok || !strings.EqualFold(strings.TrimSpace(espnCircuitName), link.name) {
		return
	}
	event.Circuit = referenceCircuits[link.circuit]
}
