package handlers

import (
	"testing"

	"novastream/services/accounts"
)

func TestHouseholdCannotRaisePersonStreamLimitAboveHousehold(t *testing.T) {
	t.Setenv("STRMR_INITIAL_ADMIN_PASSWORD", "fixture-master-password")
	svc, err := accounts.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	capped, err := svc.Create("capped", "fixture-account-password")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetMaxStreams(capped.ID, 2); err != nil {
		t.Fatal(err)
	}
	open, err := svc.Create("open", "fixture-account-password")
	if err != nil {
		t.Fatal(err)
	}
	h := &AdminUIHandler{accountsService: svc}
	limit := func(n int) *int { return &n }

	for _, tc := range []struct {
		name      string
		accountID string
		limit     *int
		wantError bool
	}{
		{"unset", capped.ID, nil, false},
		{"zero means household limit", capped.ID, limit(0), false},
		{"within household limit", capped.ID, limit(2), false},
		{"above household limit", capped.ID, limit(3), true},
		{"unlimited household", open.ID, limit(10), false},
	} {
		got := h.householdStreamLimitViolation(tc.accountID, tc.limit) != ""
		if got != tc.wantError {
			t.Errorf("%s: violation=%v, want %v", tc.name, got, tc.wantError)
		}
	}
}

func TestStreamLimitIsAPlaybackSettingWithoutDeviceScope(t *testing.T) {
	playback := SettingsSchema["playback"].(map[string]interface{})["fields"].(map[string]interface{})
	field, ok := playback["maxConcurrentStreams"].(map[string]interface{})
	if !ok {
		t.Fatal("playback.maxConcurrentStreams missing from the settings schema")
	}
	if field["noDeviceScope"] != true {
		t.Fatal("stream limit must not be offered as a per-device setting")
	}
	if field["userEditableEligible"] == true {
		t.Fatal("stream limit must not be exposable in the apps' own settings")
	}
}
