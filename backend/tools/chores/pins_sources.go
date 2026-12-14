package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

func windowsFacts(root string, args, pip map[string]string) []Fact {
	lock := filepath.Join(root, "windows/dependencies.lock")
	b, err := os.ReadFile(lock)
	if err != nil {
		return []Fact{failed(Fact{Chore: pinChore, Name: "windows/dependencies.lock"}, err)}
	}
	text := string(b)
	var facts []Fact
	for _, p := range windowsLines {
		f := Fact{Chore: pinChore, Name: p.name, Note: p.note}
		m := regexp.MustCompile(p.pattern).FindStringSubmatch(text)
		if m == nil {
			facts = append(facts, failed(f, fmt.Errorf("%s: %s not found", lock, p.pattern)))
			continue
		}
		f.Repo = m[1]
		cycles, err := eolCycles(p.product)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		facts = append(facts, windowsLineCompare(f, p.product, cycles, time.Now()))
	}
	f := Fact{Chore: pinChore, Name: "Windows lock vs Dockerfile", Repo: "windows/dependencies.lock", Upstream: "backend/Dockerfile", Status: "same"}
	reqs, err := os.ReadFile(filepath.Join(root, "windows/python-requirements.txt"))
	if err != nil {
		return append(facts, failed(f, err))
	}
	if diffs := windowsDrift(text, string(reqs), args, pip); len(diffs) > 0 {
		f.Status, f.Note = "differs", strings.Join(diffs, "; ")
	}
	return append(facts, f)
}

// windowsLineCompare compares a Windows pin with the newest release of its
// line. Python lines past their bugfix phase get no new Windows binaries, so
// there the row points at the newest line that still has them.
func windowsLineCompare(f Fact, product string, cycles []eolCycle, now time.Time) Fact {
	line := minorOf(f.Repo)
	if product == "postgresql" {
		line = fmt.Sprint(majorOf(f.Repo))
	}
	for _, c := range cycles {
		if c.cycle() != line {
			continue
		}
		f.Upstream = c.Latest + " (newest " + line + ".x, EOL " + dash(asDate(c.EOL)) + ")"
		if product == "python" && supportEnded(c.Support, now) {
			target := ""
			for _, n := range cycles {
				if n.releasedBy(now) && !supportEnded(n.Support, now) {
					target = n.cycle()
				}
			}
			f.Status = "info"
			f.Note = line + " is security-only: no new embed zips, its fixes can't be pinned"
			if target != "" {
				f.Note += "; the oldest line with bugfix releases is " + target + " (a minor move, not a patch)"
			}
			return f
		}
		return versionStatus(f, f.Repo, c.Latest, versionLess)
	}
	return failed(f, fmt.Errorf("endoflife.date has no %s %s", product, line))
}

// windowsDrift lists the tools whose Windows pin differs from the image's.
func windowsDrift(lock, requirements string, args, pip map[string]string) []string {
	var diffs []string
	check := func(name, pattern, want string) {
		m := regexp.MustCompile(pattern).FindStringSubmatch(lock)
		switch {
		case m == nil:
			diffs = append(diffs, name+": not found in the lock")
		case want != "" && m[1] != want:
			diffs = append(diffs, fmt.Sprintf("%s %s (image %s)", name, m[1], want))
		}
	}
	check("yt-dlp", `yt-dlp/releases/download/([^/]+)/`, args["YTDLP_VERSION"])
	check("deno", `deno/releases/download/v([^/]+)/`, args["DENO_VERSION"])
	check("ccextractor", `ccextractor/releases/download/v([^/]+)/`, args["CCEXTRACTOR_VERSION"])
	check("BtbN build", `FFmpeg-Builds/releases/download/([^/]+)/`, args["BTBN_FFMPEG_RELEASE"])
	have := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^([A-Za-z0-9_.\-]+)==(\S+)`).FindAllStringSubmatch(strings.ReplaceAll(requirements, "\r", ""), -1) {
		have[strings.ToLower(m[1])] = m[2]
	}
	for _, name := range sortedKeys(pip) {
		v, ok := have[name]
		switch {
		case !ok:
			diffs = append(diffs, "pip "+name+": not in python-requirements.txt")
		case v != pip[name]:
			diffs = append(diffs, fmt.Sprintf("pip %s %s (image %s)", name, v, pip[name]))
		}
	}
	return diffs
}

// --- lookups ---

func getJSON(url string, out any) error {
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// matchingTags lists a GitHub repo's tag names that start with prefix.
func matchingTags(repo, prefix string) ([]string, error) {
	var refs []struct {
		Ref string `json:"ref"`
	}
	if err := githubGet("repos/"+repo+"/git/matching-refs/tags/"+prefix, &refs); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, strings.TrimPrefix(r.Ref, "refs/tags/"))
	}
	return out, nil
}

// dockerHubTag returns the index digest a Docker Hub tag points at and when
// it was last pushed. name is the Hub repository ("library/debian").
func dockerHubTag(name, tag string) (digest, updated string, err error) {
	var t struct {
		Digest      string    `json:"digest"`
		LastUpdated time.Time `json:"last_updated"`
	}
	if err := getJSON(dockerHubAPI+"repositories/"+name+"/tags/"+tag, &t); err != nil {
		return "", "", err
	}
	if t.Digest == "" {
		return "", "", fmt.Errorf("Docker Hub %s:%s: no digest", name, tag)
	}
	return t.Digest, t.LastUpdated.Format("2006-01-02"), nil
}

// goLatestPatch returns the newest stable "1.26.N" from go.dev.
func goLatestPatch(minor string) (string, error) {
	var rels []struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
	}
	if err := getJSON(goDevDL+"?mode=json&include=all", &rels); err != nil {
		return "", err
	}
	var tags []string
	for _, r := range rels {
		if r.Stable {
			tags = append(tags, strings.TrimPrefix(r.Version, "go"))
		}
	}
	if best := newestPatch(tags, "", minor); best != "" {
		return best, nil
	}
	return "", fmt.Errorf("go.dev lists no stable go%s.x", minor)
}

func pypiLatest(name string) (string, error) {
	var p struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := getJSON(pypiAPI+name+"/json", &p); err != nil {
		return "", err
	}
	return p.Info.Version, nil
}

// eolCycle is one release line on endoflife.date. Date fields are a date
// string or a boolean.
type eolCycle struct {
	Cycle       any    `json:"cycle"`
	Codename    string `json:"codename"`
	ReleaseDate string `json:"releaseDate"`
	Support     any    `json:"support"`
	EOL         any    `json:"eol"`
	LTS         any    `json:"lts"`
	Latest      string `json:"latest"`
}

func (c eolCycle) cycle() string { return fmt.Sprint(c.Cycle) }

func (c eolCycle) releasedBy(now time.Time) bool {
	t, err := time.Parse("2006-01-02", c.ReleaseDate)
	return err == nil && !t.After(now)
}

// eolCycles returns a product's release lines, newest first.
func eolCycles(product string) ([]eolCycle, error) {
	var cycles []eolCycle
	err := getJSON(endoflifeAPI+product+".json", &cycles)
	return cycles, err
}

func asDate(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "passed"
		}
		return "not set"
	}
	return ""
}

// supportDate words endoflife.date's support field: a date, or a bool
// meaning "still supported".
func supportDate(v any) string {
	if b, ok := v.(bool); ok {
		if b {
			return "further notice"
		}
		return "already ended"
	}
	return dash(asDate(v))
}

// eolDate words endoflife.date's eol field: a date, or a bool meaning
// "has ended".
func eolDate(v any) string {
	if b, ok := v.(bool); ok {
		if b {
			return "already ended"
		}
		return "further notice"
	}
	return dash(asDate(v))
}

// supportEnded reads endoflife.date's support field, which is a date or a
// bool meaning "still supported" (unlike eol, where true means "ended").
func supportEnded(v any, now time.Time) bool {
	if b, ok := v.(bool); ok {
		return !b
	}
	return dateBefore(asDate(v), now)
}

// dateBefore reports whether an endoflife.date date ("2026-07-11", or true
// for "already") is before now.
func dateBefore(d string, now time.Time) bool {
	if d == "passed" {
		return true
	}
	t, err := time.Parse("2006-01-02", d)
	return err == nil && t.Before(now)
}

// isLTS reads endoflife.date's lts field: true, or the date LTS starts.
func isLTS(v any, now time.Time) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		t, err := time.Parse("2006-01-02", x)
		return err == nil && !t.After(now)
	}
	return false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
