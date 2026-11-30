package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"novastream/models"
)

type aiStatusFake struct {
	fakeMetadataService
	configured bool
}

func (f *aiStatusFake) AIConfigured() bool { return f.configured }

func TestGetAIStatus(t *testing.T) {
	cases := []struct {
		name    string
		service metadataService
		want    bool
	}{
		{"configured", &aiStatusFake{configured: true}, true},
		{"not configured", &aiStatusFake{configured: false}, false},
		{"no reporter", &fakeMetadataService{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &MetadataHandler{Service: tc.service}
			rec := httptest.NewRecorder()
			h.GetAIStatus(rec, httptest.NewRequest(http.MethodGet, "/api/recommendations/status", nil))
			var resp AIStatusResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatal(err)
			}
			if resp.Available != tc.want {
				t.Fatalf("available = %v, want %v", resp.Available, tc.want)
			}
		})
	}
}

func TestGetAIStatusHidesFromKids(t *testing.T) {
	h := &MetadataHandler{
		Service:      &aiStatusFake{configured: true},
		UsersService: &fakeUsersServiceForSearch{users: map[string]models.User{"kid": {ID: "kid", IsKidsProfile: true}}},
	}
	for userID, want := range map[string]bool{"kid": false, "adult": true} {
		rec := httptest.NewRecorder()
		h.GetAIStatus(rec, httptest.NewRequest(http.MethodGet, "/api/recommendations/status?userId="+userID, nil))
		var resp AIStatusResponse
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if resp.Available != want {
			t.Fatalf("%s: available = %v, want %v", userID, resp.Available, want)
		}
	}
}
