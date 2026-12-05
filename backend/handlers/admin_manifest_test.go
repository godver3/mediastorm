package handlers

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestAdminManifestDefaults(t *testing.T) {
	h := &AdminUIHandler{}
	rec := httptest.NewRecorder()
	h.AdminManifest(rec, httptest.NewRequest("GET", "/admin/manifest.webmanifest", nil))

	if ct := rec.Header().Get("Content-Type"); ct != "application/manifest+json" {
		t.Fatalf("content type = %q", ct)
	}
	var m struct {
		StartURL string `json:"start_url"`
		Scope    string `json:"scope"`
		Display  string `json:"display"`
		Icons    []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.StartURL != "/admin" || m.Scope != "/" || m.Display != "standalone" {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	if len(m.Icons) != 2 || m.Icons[0].Sizes != "192x192" || m.Icons[1].Sizes != "512x512" {
		t.Fatalf("unexpected icons: %+v", m.Icons)
	}
	for _, icon := range m.Icons {
		if icon.Src == "" || icon.Src[:12] != "/api/static/" {
			t.Fatalf("icon src = %q", icon.Src)
		}
	}
}
