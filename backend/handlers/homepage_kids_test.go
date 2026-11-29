package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"novastream/models"
)

type homepageMetadataStub struct {
	movieCerts  map[string]string
	seriesCerts map[string]string
}

func (s homepageMetadataStub) MovieDetails(_ context.Context, q models.MovieDetailsQuery) (*models.Title, error) {
	return &models.Title{Name: q.Name, MediaType: "movie", Certification: s.movieCerts[q.Name]}, nil
}

func (s homepageMetadataStub) SeriesDetails(_ context.Context, q models.SeriesDetailsQuery) (*models.SeriesDetails, error) {
	return &models.SeriesDetails{Title: models.Title{Name: q.Name, MediaType: "series", Certification: s.seriesCerts[q.Name]}}, nil
}

func TestDashboardShelfAppliesKidsRatingLimits(t *testing.T) {
	handler := NewHomepageHandler(nil)
	handler.SetUserService(homepageUsersStub{users: []models.User{
		{ID: "adult", Name: "Adult", ActivityPrivacy: models.ActivityPrivacyShared},
		{ID: "kid", Name: "Kid", IsKidsProfile: true, KidsMode: "rating", KidsMaxMovieRating: "PG", KidsMaxTVRating: "TV-Y7"},
		{ID: "legacy-kid", Name: "Legacy", IsKidsProfile: true, KidsMode: "rating", KidsMaxRating: "PG"},
		{ID: "curated", Name: "Curated", IsKidsProfile: true, KidsMode: kidsModeContentList},
	}})
	handler.SetMetadataService(homepageMetadataStub{
		movieCerts:  map[string]string{"Cars": "G", "Alien": "R"},
		seriesCerts: map[string]string{"Bluey": "TV-Y", "Succession": "TV-MA"},
	})
	stream := func(id, mediaType, title string) StreamInfo {
		s := StreamInfo{ID: id, ProfileID: "adult", ProfileName: "Adult", MediaType: mediaType, Title: title}
		if mediaType == "episode" {
			s.SeasonNumber, s.EpisodeNumber = 1, 1
		}
		return s
	}
	handler.SetStreamsProvider(homepageStreamsStub{response: StreamsResponse{Streams: []StreamInfo{
		stream("cars", "movie", "Cars"),
		stream("alien", "movie", "Alien"),
		stream("unrated", "movie", "Home Video"),
		stream("bluey", "episode", "Bluey"),
		stream("succession", "episode", "Succession"),
		stream("live", "channel", "News"),
	}}})

	ids := func(userID string) []string {
		url := "/api/dashboard/shelf"
		if userID != "" {
			url += "?userId=" + userID
		}
		rec := httptest.NewRecorder()
		handler.GetDashboardShelf(rec, httptest.NewRequest(http.MethodGet, url, nil))
		var resp DashboardShelfResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		out := make([]string, 0, len(resp.Streams))
		for _, s := range resp.Streams {
			out = append(out, s.ID)
		}
		return out
	}

	cases := map[string][]string{
		"":           {"cars", "alien", "unrated", "bluey", "succession", "live"},
		"adult":      {"cars", "alien", "unrated", "bluey", "succession", "live"},
		"kid":        {"cars", "bluey"},
		"legacy-kid": {"cars"}, // a movie cap can't rate TV certifications: fail closed
		"curated":    {},
	}
	for userID, want := range cases {
		got := ids(userID)
		if len(got) != len(want) {
			t.Errorf("userId=%q: got %v, want %v", userID, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("userId=%q: got %v, want %v", userID, got, want)
				break
			}
		}
	}
}
