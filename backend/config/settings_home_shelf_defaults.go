package config

import (
	"strings"
)

func ensureDefaultHomeShelves(shelves []ShelfConfig, profile bool) ([]ShelfConfig, bool) {
	if len(shelves) == 0 {
		return defaultHomeShelfConfigs(profile), true
	}

	nextShelves := append([]ShelfConfig(nil), shelves...)
	changed := false

	hasShelf := func(id string) bool {
		for _, shelf := range nextShelves {
			if shelf.ID == id {
				return true
			}
		}
		return false
	}

	// Tonight is experimental. Disable any materialized copy during startup
	// migration until it is ready to be exposed as a supported setting.
	for i := range nextShelves {
		if nextShelves[i].ID == "tonight" && nextShelves[i].Enabled {
			nextShelves[i].Enabled = false
			changed = true
		}
	}

	// Rename only legacy generated TMDB names. User-provided shelf names remain
	// untouched, including custom names for the same source types.
	if !profile {
		for i := range nextShelves {
			shelf := &nextShelves[i]
			if !strings.EqualFold(strings.TrimSpace(shelf.Type), "tmdb") {
				continue
			}
			var nextName string
			switch strings.ToLower(strings.TrimSpace(shelf.TMDBSourceType)) {
			case "public-list":
				if shelf.Name == "TMDB List" {
					nextName = "List"
				}
			case "movie-collection":
				if shelf.Name == "TMDB Movie Collection" {
					nextName = "Movie Collection"
				}
			case "custom-discover":
				if shelf.Name == "TMDB Discover" {
					nextName = "Discover"
				}
			}
			if nextName != "" {
				shelf.Name = nextName
				changed = true
			}
		}
	}

	if !hasShelf("top-ten") {
		// Insert at the very top (order 0), shifting everything else down
		for i := range nextShelves {
			nextShelves[i].Order++
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "top-ten",
			Name:    "Top 10 Today",
			Enabled: true,
			Order:   0,
		})
		changed = true
	}

	if !hasShelf("my-upcoming") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "my-upcoming",
			Name:    "My Upcoming",
			Enabled: true,
			Order:   insertOrder,
			Sort:    "air-date-asc",
		})
		changed = true
	} else {
		for i := range nextShelves {
			if nextShelves[i].ID == "my-upcoming" && nextShelves[i].Sort == "" {
				nextShelves[i].Sort = "air-date-asc"
				changed = true
			}
		}
	}

	if !hasShelf("my-recommended") && !hasShelf("gemini-recs") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "my-recommended",
			Name:    "My Recommended",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("calendar") {
		insertOrder := 4
		for _, shelf := range nextShelves {
			if shelf.ID == "my-upcoming" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "calendar",
			Name:    "Coming Up",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("my-recently-aired") {
		insertOrder := 5
		for _, shelf := range nextShelves {
			if shelf.ID == "calendar" {
				insertOrder = shelf.Order + 1
				break
			}
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "my-recently-aired",
			Name:    "My Recently Aired",
			Enabled: true,
			Order:   insertOrder,
			CalendarSources: CalendarSourceSettings{
				Watchlist:   boolPtr(true),
				History:     boolPtr(false),
				Trending:    boolPtr(false),
				TopTrending: boolPtr(false),
				MDBLists:    boolPtr(false),
			},
		})
		changed = true
	}

	if !hasShelf("tonight") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{ID: "tonight", Name: "Tonight", Enabled: false, Order: insertOrder})
		changed = true
	}

	if !hasShelf("streaming-services") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "trending-tv" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "streaming-services",
			Name:    "Streaming Services",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("live-favorites") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "streaming-services" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "live-favorites",
			Name:    "Favorite Channels",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("recordings") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "live-favorites" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "recordings",
			Name:    "Recordings",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("popular-on-server") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "live-favorites" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:                 "popular-on-server",
			Name:               "Popular on This Server",
			Enabled:            false,
			Order:              insertOrder,
			Limit:              20,
			ActivityWindowDays: 90,
			MinimumProfiles:    2,
		})
		changed = true
	}

	if !hasShelf("recently-watched") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "popular-on-server" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}

		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}

		nextShelves = append(nextShelves, ShelfConfig{
			ID:                 "recently-watched",
			Name:               "Recently Watched",
			Enabled:            false,
			Order:              insertOrder,
			Limit:              20,
			ActivityWindowDays: 14,
			MaxItemsPerProfile: 3,
		})
		changed = true
	}

	if profile && !hasShelf("dashboard") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "recently-watched" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "dashboard",
			Name:    "Dashboard",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("permanent-prequeue") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "recently-watched" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "permanent-prequeue",
			Name:    "Permanent Prequeue",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("set-aside") {
		insertOrder := -1
		for _, shelf := range nextShelves {
			if shelf.ID == "permanent-prequeue" {
				insertOrder = shelf.Order + 1
				break
			}
			if shelf.Order > insertOrder {
				insertOrder = shelf.Order + 1
			}
		}
		if insertOrder < 0 {
			insertOrder = 0
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "set-aside",
			Name:    "Set Aside",
			Enabled: false,
			Order:   insertOrder,
		})
		changed = true
	}

	if !hasShelf("watch-something") {
		insertOrder := 2
		for _, shelf := range nextShelves {
			if shelf.ID == "continue-watching" {
				insertOrder = shelf.Order + 1
				break
			}
		}
		for i := range nextShelves {
			if nextShelves[i].Order >= insertOrder {
				nextShelves[i].Order++
			}
		}
		nextShelves = append(nextShelves, ShelfConfig{
			ID:      "watch-something",
			Name:    "Watch Something",
			Enabled: true,
			Order:   insertOrder,
		})
		changed = true
	}

	for i := range nextShelves {
		switch nextShelves[i].ID {
		case "popular-on-server":
			if nextShelves[i].Limit <= 0 {
				nextShelves[i].Limit = 20
				changed = true
			}
			if nextShelves[i].ActivityWindowDays < 7 || nextShelves[i].ActivityWindowDays > 365 {
				nextShelves[i].ActivityWindowDays = 90
				changed = true
			}
			if nextShelves[i].MinimumProfiles < 1 || nextShelves[i].MinimumProfiles > 100 {
				nextShelves[i].MinimumProfiles = 2
				changed = true
			}
		case "recently-watched":
			if nextShelves[i].Limit <= 0 {
				nextShelves[i].Limit = 20
				changed = true
			}
			if nextShelves[i].ActivityWindowDays < 1 || nextShelves[i].ActivityWindowDays > 90 {
				nextShelves[i].ActivityWindowDays = 14
				changed = true
			}
			if nextShelves[i].MaxItemsPerProfile < 1 || nextShelves[i].MaxItemsPerProfile > 20 {
				nextShelves[i].MaxItemsPerProfile = 3
				changed = true
			}
		}
	}

	return nextShelves, changed
}
