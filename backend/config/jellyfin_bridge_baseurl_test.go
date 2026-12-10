package config

import "testing"

func TestNormalizeJellyfinBaseURL(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"", "", true},
		{" / ", "", true},
		{"jellyfin", "/jellyfin", true},
		{"/jellyfin/", "/jellyfin", true},
		{"/media/Jelly-fin_2.0~x", "/media/Jelly-fin_2.0~x", true},
		{"/a b", "", false},
		{"/a//b", "", false},
		{"/../x", "", false},
		{"/jelly?fin", "", false},
		{"https://host/jellyfin", "", false},
		{"/web", "", false},
		{"/WEB/x", "", false},
		{"/users", "", false},
		{"/Items/jellyfin", "", false},
		{"/socket", "", false},
		{"/userstuff", "/userstuff", true},
		{"/media/users", "/media/users", true},
	}
	for _, tc := range cases {
		got, ok := NormalizeJellyfinBaseURL(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeJellyfinBaseURL(%q) = %q, %v; want %q, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
