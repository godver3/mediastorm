package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeUpstreams points every lookup at one test server answering path ->
// body (404 for anything else) and records the requests.
func fakeUpstreams(t *testing.T, routes map[string]string) *[]*http.Request {
	t.Helper()
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		body, ok := routes[r.URL.RequestURI()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	saved := []*string{&githubAPI, &goProxy, &dockerHubAPI, &goDevDL, &pypiAPI, &endoflifeAPI}
	old := make([]string, len(saved))
	for i, p := range saved {
		old[i] = *p
	}
	t.Cleanup(func() {
		for i, p := range saved {
			*p = old[i]
		}
	})
	githubAPI = srv.URL + "/gh/"
	goProxy = srv.URL + "/proxy/"
	dockerHubAPI = srv.URL + "/hub/"
	goDevDL = srv.URL + "/godev/"
	pypiAPI = srv.URL + "/pypi/"
	endoflifeAPI = srv.URL + "/eol/"
	return &seen
}

func TestLatestReleaseTakesHighestVersionNotNewestPublished(t *testing.T) {
	seen := fakeUpstreams(t, map[string]string{
		"/gh/repos/jellyfin/jellyfin/releases?per_page=100": `[
			{"tag_name": "v10.11.12", "published_at": "2026-12-08T00:00:00Z"},
			{"tag_name": "v12.5.0-rc1", "prerelease": true, "published_at": "2026-12-07T00:00:00Z"},
			{"tag_name": "v12.6.0", "draft": true, "published_at": "2026-12-06T00:00:00Z"},
			{"tag_name": "v12.4.1", "published_at": "2026-11-30T00:00:00Z"},
			{"tag_name": "v12.4.0", "published_at": "2026-11-01T00:00:00Z"}
		]`,
	})
	t.Setenv("GITHUB_TOKEN", "test-token")
	tag, date, err := latestRelease("jellyfin/jellyfin")
	if err != nil || tag != "v12.4.1" || date != "2026-11-30" {
		t.Fatalf("latestRelease = %q %q %v; want the highest stable release, not the latest backport", tag, date, err)
	}
	r := (*seen)[0]
	if r.Header.Get("Authorization") != "" {
		t.Fatal("GitHub token sent to a host that is not api.github.com")
	}
	if r.Header.Get("Accept") != "application/vnd.github+json" {
		t.Fatalf("Accept = %q", r.Header.Get("Accept"))
	}
}

func TestLatestReleaseErrors(t *testing.T) {
	fakeUpstreams(t, map[string]string{
		"/gh/repos/only/prereleases/releases?per_page=100": `[{"tag_name": "v2.0.0-beta", "prerelease": true}]`,
	})
	if _, _, err := latestRelease("only/prereleases"); err == nil {
		t.Fatal("no stable release must be an error")
	}
	if _, _, err := latestRelease("missing/repo"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want the HTTP status", err)
	}
}

func TestProxyVersionsAndNntppoolRow(t *testing.T) {
	fakeUpstreams(t, map[string]string{
		"/proxy/github.com/javi11/nntppool/v2/@v/list": "v2.3.1\nv2.3.2\nv2.4.0-rc1\n",
		"/proxy/github.com/javi11/nntppool/v3/@v/list": "v3.0.0\n",
		"/proxy/github.com/javi11/nntppool/v5/@v/list": "v5.0.1\nv5.0.2\n",
	})
	v, err := proxyVersions("github.com/javi11/nntppool/v2")
	if err != nil || len(v) != 3 {
		t.Fatalf("proxyVersions = %v, %v", v, err)
	}
	if v, err := proxyVersions("github.com/javi11/nntppool/v9"); err != nil || v != nil {
		t.Fatalf("unknown module = %v, %v; want none and no error", v, err)
	}
	if got := highestRelease(v); got != "v2.3.2" {
		t.Fatalf("highestRelease = %q, want pre-releases skipped", got)
	}

	f := nntppoolCompare(Fact{}, "v2.3.2", []string{"v2.3.2", "v3.0.0", "v5.0.2"})
	if f.Status != "same" || f.Upstream != "v2.3.2" || !strings.Contains(f.Note, "v3.0.0, v5.0.2") {
		t.Fatalf("fact = %+v; want same within v2, newer majors noted", f)
	}
	f = nntppoolCompare(Fact{}, "v2.3.1", []string{"v2.3.2", "v5.0.2"})
	if f.Status != "newer upstream" {
		t.Fatalf("fact = %+v", f)
	}
	f = nntppoolCompare(Fact{}, "v5.0.2", []string{"v2.3.2", "v5.0.2"})
	if f.Status != "same" || f.Note != "" {
		t.Fatalf("fact = %+v; older majors are not news", f)
	}
}

func TestPinLookups(t *testing.T) {
	fakeUpstreams(t, map[string]string{
		"/gh/repos/jellyfin/jellyfin-ffmpeg/git/matching-refs/tags/v7.1": `[{"ref": "refs/tags/v7.1.3-1"}, {"ref": "refs/tags/v7.1.3-2"}]`,
		"/hub/repositories/library/debian/tags/bookworm-slim":            `{"digest": "sha256:abc", "last_updated": "2026-12-01T10:00:00Z"}`,
		"/hub/repositories/library/empty/tags/x":                         `{"digest": ""}`,
		"/godev/?mode=json&include=all":                                  `[{"version": "go1.27rc1", "stable": false}, {"version": "go1.26.12", "stable": true}, {"version": "go1.26.9", "stable": true}, {"version": "go1.25.20", "stable": true}]`,
		"/pypi/yt-dlp/json":                                              `{"info": {"version": "2026.12.06"}}`,
		"/eol/debian.json":                                               `[{"cycle": "13", "codename": "Trixie", "support": true, "eol": "2030-06-30"}]`,
	})
	tags, err := matchingTags("jellyfin/jellyfin-ffmpeg", "v7.1")
	if err != nil || strings.Join(tags, ",") != "v7.1.3-1,v7.1.3-2" {
		t.Fatalf("matchingTags = %v, %v", tags, err)
	}
	digest, updated, err := dockerHubTag("library/debian", "bookworm-slim")
	if err != nil || digest != "sha256:abc" || updated != "2026-12-01" {
		t.Fatalf("dockerHubTag = %q %q %v", digest, updated, err)
	}
	if _, _, err := dockerHubTag("library/empty", "x"); err == nil {
		t.Fatal("a tag without a digest must be an error")
	}
	if v, err := goLatestPatch("1.26"); err != nil || v != "1.26.12" {
		t.Fatalf("goLatestPatch = %q, %v", v, err)
	}
	if _, err := goLatestPatch("1.30"); err == nil {
		t.Fatal("no release of the line must be an error")
	}
	if v, err := pypiLatest("yt-dlp"); err != nil || v != "2026.12.06" {
		t.Fatalf("pypiLatest = %q, %v", v, err)
	}
	cycles, err := eolCycles("debian")
	if err != nil || len(cycles) != 1 || cycles[0].Codename != "Trixie" || supportDate(cycles[0].Support) != "further notice" {
		t.Fatalf("eolCycles = %+v, %v", cycles, err)
	}
	if _, err := eolCycles("nonexistent"); err == nil {
		t.Fatal("404 must be an error")
	}
}

func TestVersionStatus(t *testing.T) {
	for _, c := range []struct{ have, up, want string }{
		{"12.4.0", "v12.4.1", "newer upstream"},
		{"12.4.1", "v12.4.1", "same"},
		{"12.4.1", "v10.11.12", "differs"},
	} {
		if f := versionStatus(Fact{}, c.have, c.up, versionLess); f.Status != c.want {
			t.Errorf("versionStatus(%s, %s) = %+v, want %s", c.have, c.up, f, c.want)
		}
	}
	if f := versionStatus(Fact{Note: "kept"}, "2", "1", versionLess); f.Note != "kept" {
		t.Errorf("an existing note was replaced: %+v", f)
	}
}

func TestStealthFactsNeedTheOpenSSLPin(t *testing.T) {
	facts := stealthFacts(t.TempDir())
	last := facts[len(facts)-1]
	if last.Name != "proxy TLS runtime" || last.Status != "error" {
		t.Fatalf("missing Dockerfile pin = %+v, want an error row", last)
	}
}
