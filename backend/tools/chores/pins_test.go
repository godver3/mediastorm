package main

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestParseImageRef(t *testing.T) {
	for _, c := range []struct {
		in   string
		want imageRef
		hub  string
	}{
		{"debian:bookworm-slim@sha256:abc", imageRef{"debian", "bookworm-slim", "sha256:abc"}, "library/debian"},
		{"golang:1.26.5-bookworm", imageRef{"golang", "1.26.5-bookworm", ""}, "library/golang"},
		{"docker.io/library/debian:trixie", imageRef{"docker.io/library/debian", "trixie", ""}, "library/debian"},
		{"mcr.microsoft.com/dotnet/sdk:10.0", imageRef{"mcr.microsoft.com/dotnet/sdk", "10.0", ""}, ""},
		{"localhost:5000/x", imageRef{"localhost:5000/x", "latest", ""}, ""},
		{"grafana/grafana", imageRef{"grafana/grafana", "latest", ""}, "grafana/grafana"},
		{"alpine@sha256:abc", imageRef{"alpine", "", "sha256:abc"}, "library/alpine"},
	} {
		got := parseImageRef(c.in)
		if got != c.want || got.hubName() != c.hub {
			t.Errorf("parseImageRef(%q) = %+v hub=%q, want %+v hub=%q", c.in, got, got.hubName(), c.want, c.hub)
		}
	}
}

func TestDockerfileParsing(t *testing.T) {
	df := "FROM --platform=$BUILDPLATFORM node:22-slim@sha256:aa AS web\r\n" +
		"ARG A=1\r\nARG A=2\nARG Q=\"x\"\n" +
		"FROM web AS again\nFROM ${BASE}\nfrom debian:trixie-slim\n" +
		"RUN /v/pip install --no-cache-dir foo==1.2 Bar_Baz==3.0.post1 \\\r\n    qux==4.5 && echo ok\n"
	if got := dockerfileArgs(df); got["A"] != "1" || got["Q"] != "x" {
		t.Errorf("args = %v", got)
	}
	want := []imageRef{{"node", "22-slim", "sha256:aa"}, {"debian", "trixie-slim", ""}}
	if got := dockerfileFroms(df); !reflect.DeepEqual(got, want) {
		t.Errorf("froms = %+v, want %+v", got, want)
	}
	if got := pipPins(df); !reflect.DeepEqual(got, map[string]string{"foo": "1.2", "bar_baz": "3.0.post1", "qux": "4.5"}) {
		t.Errorf("pip = %v", got)
	}
}

func TestBaseImageFactsOffline(t *testing.T) {
	froms := []imageRef{
		{"debian", "bookworm-slim", "sha256:aaa"},
		{"debian", "bookworm-slim", "sha256:bbb"},
		{"mcr.microsoft.com/dotnet/sdk", "10.0", ""},
		{"alpine", "", "sha256:ccc"},
	}
	got := baseImageFacts(froms)
	if len(got) != 3 || got[0].Status != "differs" || got[1].Status != "info" || got[2].Status != "info" {
		t.Errorf("facts = %+v", got)
	}
}

// The lookups find their pins in the real Dockerfile and Windows lock, so a
// renamed ARG or moved download shows up here rather than as an error row.
func TestPinsFoundInRepository(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	args := dockerfileArgs(string(b))
	names := []string{"COMSKIP_COMMIT", "BTBN_FFMPEG_RELEASE"}
	for _, p := range releasePins {
		names = append(names, p.arg)
	}
	for _, p := range sameLinePins {
		names = append(names, p.arg)
	}
	for _, n := range names {
		if args[n] == "" {
			t.Errorf("ARG %s not found in backend/Dockerfile", n)
		}
	}
	images := map[string]bool{}
	for _, r := range dockerfileFroms(string(b)) {
		images[r.hubName()] = true
	}
	for _, img := range []string{"library/golang", "library/node", "library/debian"} {
		if !images[img] {
			t.Errorf("no %s image in backend/Dockerfile", img)
		}
	}
	pip := pipPins(string(b))
	for _, name := range []string{"parsett", "subliminal"} {
		if pip[name] == "" {
			t.Errorf("pip pin %s not found in backend/Dockerfile (found %v)", name, pip)
		}
	}
	lock, err := os.ReadFile("../../windows/dependencies.lock")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range windowsLines {
		if regexp.MustCompile(p.pattern).FindStringSubmatch(string(lock)) == nil {
			t.Errorf("%s: %s not found in windows/dependencies.lock", p.name, p.pattern)
		}
	}
	reqs, err := os.ReadFile("../../windows/python-requirements.txt")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range windowsDrift(string(lock), string(reqs), map[string]string{}, map[string]string{}) {
		t.Errorf("windows lock: %s", d)
	}
}

func TestWindowsDrift(t *testing.T) {
	lock := "Y=https://github.com/yt-dlp/yt-dlp/releases/download/2026.08.19/yt-dlp.exe\n" +
		"D=https://github.com/denoland/deno/releases/download/v2.9.3/deno.zip\n" +
		"C=https://github.com/CCExtractor/ccextractor/releases/download/v0.96.6/c.zip\n" +
		"F=https://github.com/BtbN/FFmpeg-Builds/releases/download/autobuild-2026-07-31-14-10/f.zip\n"
	args := map[string]string{"YTDLP_VERSION": "2026.12.06", "DENO_VERSION": "2.9.3", "CCEXTRACTOR_VERSION": "0.96.6", "BTBN_FFMPEG_RELEASE": "autobuild-2026-07-31-14-10"}
	got := windowsDrift(lock, "subliminal==2.6.0\r\nparsett==1.8.5\n", args, map[string]string{"subliminal": "2.8.0", "parsett": "1.8.5", "extra": "1.0"})
	want := []string{"yt-dlp 2026.08.19 (image 2026.12.06)", "pip extra: not in python-requirements.txt", "pip subliminal 2.6.0 (image 2.8.0)"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("drift = %q, want %q", got, want)
	}
}

func TestPinLess(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"7.1.4-3", "v7.1.4-10", true},
		{"7.1.4-3", "v7.1.4-3", false},
		{"7.1.4-3", "v8.1.3-2", true},
		{"2026.08.19", "2026.12.06", true},
		{"v2.4.0", "v26.07.0", true},
		{"2.6.0", "2.6.0", false},
	} {
		if got := pinLess(c.a, c.b); got != c.want {
			t.Errorf("pinLess(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestNewestPatch(t *testing.T) {
	tags := []string{"openssl-3.5.9", "openssl-3.5.10", "openssl-3.5.0-beta1", "openssl-3.5.11-alpha1", "openssl-3.50.1"}
	if got := newestPatch(tags, "openssl-", "3.5"); got != "openssl-3.5.10" {
		t.Errorf("newestPatch = %q", got)
	}
	if got := newestPatch([]string{"1.26.9", "1.26.12", "1.27rc1"}, "", "1.26"); got != "1.26.12" {
		t.Errorf("newestPatch go = %q", got)
	}
	if got := newestPatch([]string{"n5.1", "n5.1.6", "n5.1.11", "n5.10.1"}, "n", "5.1"); got != "n5.1.11" {
		t.Errorf("newestPatch ffmpeg = %q", got)
	}
	if got := newestPatch([]string{"v7.1.3-6", "v7.1.4-1", "v7.1.4-3", "v7.1.4-10"}, "v", "7.1"); got != "v7.1.4-10" {
		t.Errorf("newestPatch jellyfin = %q", got)
	}
	if got := newestPatch(tags, "openssl-", "3.6"); got != "" {
		t.Errorf("newestPatch none = %q", got)
	}
	f := sameLineCompare(Fact{Repo: "5.1.6"}, []string{"n5.1.6", "n5.1.11"}, "n", "5.1")
	if f.Status != "newer upstream" || !strings.HasPrefix(f.Upstream, "5.1.11 ") {
		t.Errorf("sameLineCompare = %+v", f)
	}
}

func TestBtbnFact(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	if f := btbnFact("autobuild-2026-07-31-14-10", now); f.Upstream != "131 days old" || f.Status != "info" {
		t.Errorf("fact = %+v", f)
	}
	if f := btbnFact("autobuild-2026-01-31-14-10", now); f.Status != "info" || !strings.HasPrefix(f.Note, "over six months old") {
		t.Errorf("old build = %+v", f)
	}
}

func TestEndOfLifeRows(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	debian := []eolCycle{
		{Cycle: "14", Codename: "Forky", ReleaseDate: "2027-07-01"},
		{Cycle: "13", Codename: "Trixie", ReleaseDate: "2025-08-09", Support: "2028-08-09", EOL: "2030-06-30"},
		{Cycle: "12", Codename: "Bookworm", ReleaseDate: "2023-06-10", Support: "2026-07-11", EOL: "2028-06-30"},
	}
	f := debianCompare(Fact{}, "bookworm", debian, now)
	if f.Status != "newer upstream" || f.Repo != "bookworm (12)" || f.Upstream != "trixie (13)" || !strings.Contains(f.Note, "until 2026-07-11, LTS until 2028-06-30") {
		t.Errorf("debian = %+v", f)
	}
	if f := debianCompare(Fact{}, "trixie", debian, now); f.Status != "same" {
		t.Errorf("debian trixie = %+v", f)
	}
	// endoflife.date writes support: true for "supported, no end date yet".
	debian[1].Support, debian[1].EOL = true, false
	if f := debianCompare(Fact{}, "trixie", debian, now); !strings.Contains(f.Note, "until further notice, LTS until further notice") {
		t.Errorf("debian open-ended = %+v", f)
	}

	node := []eolCycle{
		{Cycle: "27", ReleaseDate: "2027-04-20", LTS: false},
		{Cycle: "26", ReleaseDate: "2026-04-22", LTS: "2026-10-28", EOL: "2029-04-30"},
		{Cycle: "24", ReleaseDate: "2025-05-06", LTS: "2025-10-28", EOL: "2028-04-30"},
		{Cycle: "22", ReleaseDate: "2024-04-24", LTS: "2024-10-29", EOL: "2027-04-30"},
	}
	if f := nodeCompare(Fact{}, 22, node, now); f.Status != "newer upstream" || f.Upstream != "EOL 2027-04-30, newest LTS 26" {
		t.Errorf("node 22 = %+v", f)
	}
	if f := nodeCompare(Fact{}, 26, node, now); f.Status != "info" || f.Upstream != "EOL 2029-04-30" {
		t.Errorf("node 26 = %+v", f)
	}

	python := []eolCycle{
		{Cycle: "3.15", ReleaseDate: "2026-10-01", Support: "2028-10-01", EOL: "2031-10-31", Latest: "3.15.0"},
		{Cycle: "3.14", ReleaseDate: "2025-10-07", Support: "2027-10-01", EOL: "2030-10-31", Latest: "3.14.2"},
		{Cycle: "3.13", ReleaseDate: "2024-10-07", Support: "2026-10-01", EOL: "2029-10-31", Latest: "3.13.9"},
		{Cycle: "3.12", ReleaseDate: "2023-10-02", Support: "2025-04-02", EOL: "2028-10-31", Latest: "3.12.16"},
		{Cycle: "2.1", ReleaseDate: "2001-04-17", Support: false, EOL: "2002-04-09", Latest: "2.1.3"},
	}
	if f := windowsLineCompare(Fact{Repo: "3.12.10"}, "python", python, now); f.Status != "info" || !strings.Contains(f.Note, "is 3.14") {
		t.Errorf("python 3.12 = %+v", f)
	}
	if f := windowsLineCompare(Fact{Repo: "3.14.1"}, "python", python, now); f.Status != "newer upstream" {
		t.Errorf("python 3.14 = %+v", f)
	}
	pg := []eolCycle{{Cycle: 16, Latest: "16.16", EOL: true}}
	if f := windowsLineCompare(Fact{Repo: "16.15"}, "postgresql", pg, now); f.Status != "newer upstream" || !strings.Contains(f.Upstream, "EOL passed") {
		t.Errorf("postgres = %+v", f)
	}
}
