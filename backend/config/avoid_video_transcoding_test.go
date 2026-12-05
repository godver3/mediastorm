package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Settings saved before Avoid Video Transcoding became server-wide: the
// bridge's boolean carries over (true inherits, false stays off) and the
// new server-wide setting defaults to on.
func TestLoadMigratesAvoidVideoTranscoding(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		bridge         PreferenceSwitch
		transmux       bool
	}{
		{"bridge on", `{"transmux":{"enabled":true,"disableVideoTranscoding":true},"jellyfinBridge":{"autoAvoidVideoTranscoding":true}}`, PreferenceInherit, true},
		{"bridge off", `{"transmux":{"enabled":true},"jellyfinBridge":{"autoAvoidVideoTranscoding":false}}`, PreferenceOff, true},
		{"no bridge section", `{"transmux":{"enabled":true}}`, PreferenceInherit, true},
		{"no transmux section", `{}`, PreferenceInherit, true},
		{"transmux reset keeps avoid off", `{"transmux":{"avoidVideoTranscoding":false}}`, PreferenceInherit, false},
		{"already migrated", `{"transmux":{"avoidVideoTranscoding":false},"jellyfinBridge":{"avoidVideoTranscoding":"on","autoAvoidVideoTranscoding":true}}`, PreferenceOn, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			if err := os.WriteFile(path, []byte(tc.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := NewManager(path).Load()
			if err != nil {
				t.Fatal(err)
			}
			if s.JellyfinBridge.AvoidVideoTranscoding != tc.bridge || s.Transmux.AvoidVideoTranscoding != tc.transmux {
				t.Fatalf("bridge %q transmux %v, want %q %v", s.JellyfinBridge.AvoidVideoTranscoding, s.Transmux.AvoidVideoTranscoding, tc.bridge, tc.transmux)
			}
		})
	}
	// Other transmux values are untouched by the backfill.
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"transmux":{"enabled":true,"disableVideoTranscoding":true,"ffmpegPath":"/usr/bin/ffmpeg"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewManager(path).Load()
	if err != nil {
		t.Fatal(err)
	}
	if !s.Transmux.DisableVideoTranscoding || s.Transmux.FFmpegPath != "/usr/bin/ffmpeg" {
		t.Fatalf("transmux = %+v", s.Transmux)
	}
}

func TestBridgeAvoidVideoTranscodingRoundTrip(t *testing.T) {
	for _, sw := range []PreferenceSwitch{PreferenceInherit, PreferenceOn, PreferenceOff} {
		raw, err := json.Marshal(JellyfinBridgeSettings{AvoidVideoTranscoding: sw})
		if err != nil {
			t.Fatal(err)
		}
		var back JellyfinBridgeSettings
		if err := json.Unmarshal(raw, &back); err != nil || back.AvoidVideoTranscoding != sw {
			t.Fatalf("%q -> %s -> %q (%v)", sw, raw, back.AvoidVideoTranscoding, err)
		}
		// Older versions read only the boolean.
		var old struct {
			AutoAvoidVideoTranscoding bool `json:"autoAvoidVideoTranscoding"`
		}
		if err := json.Unmarshal(raw, &old); err != nil || old.AutoAvoidVideoTranscoding != (sw != PreferenceOff) {
			t.Fatalf("an older version reads %s as %v", raw, old.AutoAvoidVideoTranscoding)
		}
	}
	// The admin form sends the switch as a string, next to the old boolean
	// it read.
	var form JellyfinBridgeSettings
	if err := json.Unmarshal([]byte(`{"avoidVideoTranscoding":"off","autoAvoidVideoTranscoding":true}`), &form); err != nil || form.AvoidVideoTranscoding != PreferenceOff {
		t.Fatalf("form = %q (%v)", form.AvoidVideoTranscoding, err)
	}

	for _, tc := range []struct {
		sw     PreferenceSwitch
		server bool
		want   bool
	}{
		{PreferenceInherit, true, true},
		{PreferenceInherit, false, false},
		{"", true, true},
		{PreferenceOn, false, true},
		{PreferenceOff, true, false},
	} {
		s := JellyfinBridgeSettings{AvoidVideoTranscoding: tc.sw, ServerAvoidVideoTranscoding: tc.server}
		if got := s.AvoidsVideoTranscoding(); got != tc.want {
			t.Errorf("%q with server %v = %v, want %v", tc.sw, tc.server, got, tc.want)
		}
	}
}

func TestDefaultsAvoidVideoTranscoding(t *testing.T) {
	d := DefaultSettings()
	if !d.Transmux.AvoidVideoTranscoding || d.JellyfinBridge.AvoidVideoTranscoding != PreferenceInherit {
		t.Fatalf("defaults: transmux %v bridge %q", d.Transmux.AvoidVideoTranscoding, d.JellyfinBridge.AvoidVideoTranscoding)
	}
}
