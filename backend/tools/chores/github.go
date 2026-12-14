package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func githubGet(path string, out any) error {
	req, err := http.NewRequest(http.MethodGet, githubAPI+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" && strings.HasPrefix(githubAPI, "https://api.github.com/") {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// latestRelease returns the highest-versioned release of a GitHub repo that
// is not a draft or a pre-release. Not /releases/latest: that is the most
// recently published one, which is a backport whenever a project ships a
// maintenance release of an older line (Jellyfin 10.11.x next to 12.x).
func latestRelease(repo string) (tag, date string, err error) {
	var rels []struct {
		TagName     string    `json:"tag_name"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
		PublishedAt time.Time `json:"published_at"`
	}
	if err := githubGet("repos/"+repo+"/releases?per_page=100", &rels); err != nil {
		return "", "", err
	}
	for _, r := range rels {
		if r.Draft || r.Prerelease || len(versionParts(r.TagName)) == 0 {
			continue
		}
		if tag == "" || versionLess(tag, r.TagName) {
			tag, date = r.TagName, r.PublishedAt.Format("2006-01-02")
		}
	}
	if tag == "" {
		return "", "", fmt.Errorf("GitHub %s: no release", repo)
	}
	return tag, date, nil
}

func latestCommit(repo, branch string) (sha, date string, err error) {
	var c struct {
		SHA    string `json:"sha"`
		Commit struct {
			Committer struct {
				Date time.Time `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	if err := githubGet("repos/"+repo+"/commits/"+branch, &c); err != nil {
		return "", "", err
	}
	return c.SHA, c.Commit.Committer.Date.Format("2006-01-02"), nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func lastField(s string) string {
	f := strings.Fields(s)
	if len(f) == 0 {
		return ""
	}
	return f[len(f)-1]
}

// versionParts parses "v12.4", "12.4.0" or "7.0.3.10918" into numbers;
// anything after the numeric part ("-rc1") is ignored.
func versionParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+ "); i >= 0 {
		v = v[:i]
	}
	var out []int
	for _, p := range strings.Split(v, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}

// versionLess reports a < b, treating missing parts as 0 ("12.4" == "12.4.0").
func versionLess(a, b string) bool {
	pa, pb := versionParts(a), versionParts(b)
	for i := 0; i < len(pa) || i < len(pb); i++ {
		x, y := 0, 0
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func majorOf(v string) int {
	if p := versionParts(v); len(p) > 0 {
		return p[0]
	}
	return 0
}
