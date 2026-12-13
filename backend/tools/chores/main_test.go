package main

import "testing"

func TestVersionLess(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"10.11.11", "v12.4", true},
		{"12.4.0", "v12.4", false},
		{"v12.4", "12.4.0", false},
		{"6.4.4.10685", "v7.0.3.10918", true},
		{"4.0.20.3014", "v4.0.20.3014", false},
		{"v2.3.2", "v5.0.2", true},
		{"v0.20.2", "v0.20.10", true},
		{"12", "v12.4", true},
		{"v12.5-rc1", "v12.4", false},
	} {
		if got := versionLess(c.a, c.b); got != c.want {
			t.Errorf("versionLess(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestRepoFactsReadTheRepository(t *testing.T) {
	commit, err := bundleCommit("../../internal/trash/bundle/trash-guides.tar.gz")
	if err != nil || len(commit) != 40 {
		t.Fatalf("bundle commit = %q, %v", commit, err)
	}
	oracle, fixtureCommit, err := fixtureInfo("../../internal/arr/testdata/parity/radarr.json.gz")
	if err != nil || oracle == "" || fixtureCommit != commit {
		t.Fatalf("fixture = %q %q, %v (bundle %q)", oracle, fixtureCommit, err, commit)
	}
	if v, err := grepConst("../../internal/jellyfinbridge/server.go", `const ServerVersion = "([^"]+)"`); err != nil || v == "" {
		t.Fatalf("ServerVersion = %q, %v", v, err)
	}
	if f := aiFacts("../.."); f[0].Status == "error" || f[0].Repo == "" {
		t.Fatalf("ai facts = %+v", f)
	}
	if v, err := grepConst("../../config/settings.go", `DefaultProwlarrUserAgent\s*=\s*"Prowlarr/([0-9.]+)`); err != nil || v == "" {
		t.Fatalf("Prowlarr UA version = %q, %v", v, err)
	}
	if v, err := grepConst("../../Dockerfile", `STEALTH_OPENSSL_VERSION=([0-9.]+)`); err != nil || v == "" {
		t.Fatalf("OpenSSL pin = %q, %v", v, err)
	}
}

func TestOSLine(t *testing.T) {
	for in, want := range map[string]string{"alpine 3.24.4": "alpine 3.24", "Ubuntu 24.04": "ubuntu 24.04", "alpine 3.24": "alpine 3.24"} {
		if got := osLine(in); got != want {
			t.Errorf("osLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUAOSFactsFromRepo(t *testing.T) {
	for _, f := range []Fact{
		uaOSFact("../..", "p", `DefaultProwlarrUserAgent\s*=\s*"Prowlarr/[0-9.]+ \(([^)]*)\)`),
		uaOSFact("../..", "r", `DefaultRadarrUserAgent\s*=\s*"Radarr/[0-9.]+ \(([^)]*)\)`),
	} {
		if f.Status != "same" || f.Repo == "" || f.Upstream == "" {
			t.Errorf("%s: %+v", f.Name, f)
		}
	}
}
