package handlers

import (
	"testing"

	"novastream/models"
)

func TestValidatePrequeueDuration(t *testing.T) {
	ep := &models.EpisodeReference{RuntimeMinutes: 50}
	cases := []struct {
		name      string
		mediaType string
		episode   *models.EpisodeReference
		runtime   int
		duration  float64
		wantErr   bool
	}{
		{"movie full length", "movie", nil, 160, 160 * 60, false},
		{"movie slightly short (credits)", "movie", nil, 160, 140 * 60, false},
		{"movie truncated", "movie", nil, 160, 6240, true},
		{"movie runtime unknown", "movie", nil, 0, 6240, false},
		{"movie duration unknown", "movie", nil, 160, 0, false},
		{"episode normal", "series", ep, 0, 49 * 60, false},
		{"episode shorter than slot", "series", ep, 0, 35 * 60, false},
		{"episode truncated", "series", ep, 0, 10 * 60, true},
		{"episode whole season", "series", ep, 0, 400 * 60, true},
		{"episode runtime unknown", "series", nil, 0, 10 * 60, false},
		{"series ignores movie runtime", "series", &models.EpisodeReference{}, 160, 10 * 60, false},
	}
	for _, tc := range cases {
		err := validatePrequeueDuration(tc.mediaType, tc.episode, tc.runtime, tc.duration)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err=%v, wantErr=%v", tc.name, err, tc.wantErr)
		}
	}
}
