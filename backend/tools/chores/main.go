// Command chores gathers the facts the maintenance chores' quick checks start
// from (see CHORES.md and the chore-* skills): what the repository targets
// and what upstream has released since. It changes nothing.
//
//	go run ./tools/chores            # from backend/: a table per chore
//	go run ./tools/chores -json      # the same as JSON, for scripts and agents
//
// Upstream lookups use the GitHub API (set GITHUB_TOKEN to avoid its rate
// limit of 60 requests an hour), the Go module proxy and, for the image pins,
// Docker Hub, go.dev, endoflife.date and PyPI. A lookup that fails is
// reported as an error for that row; the rest still run.
//
// Some chores need checks this tool can't do: AI provider deprecation pages,
// govulncheck and npm audit. Their rows say so.
package main

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Fact is one thing a chore compares: what the repository has and what
// upstream offers.
type Fact struct {
	Chore    string `json:"chore"`
	Name     string `json:"name"`
	Repo     string `json:"repo,omitempty"`
	Upstream string `json:"upstream,omitempty"`
	// Status is "same", "newer upstream", "differs", "info" or "error".
	Status string `json:"status"`
	Note   string `json:"note,omitempty"`
}

var client = &http.Client{Timeout: 20 * time.Second}

// Upstream base URLs (tests point them at fakes).
var (
	githubAPI    = "https://api.github.com/"
	goProxy      = "https://proxy.golang.org/"
	dockerHubAPI = "https://hub.docker.com/v2/"
	goDevDL      = "https://go.dev/dl/"
	pypiAPI      = "https://pypi.org/pypi/"
	endoflifeAPI = "https://endoflife.date/api/"
)

func main() {
	asJSON := flag.Bool("json", false, "print JSON instead of a table")
	root := flag.String("backend", ".", "path to the backend directory")
	flag.Parse()

	var facts []Fact
	facts = append(facts, bridgeFacts(*root)...)
	facts = append(facts, arrFacts(*root)...)
	facts = append(facts, nntppoolFacts(*root)...)
	facts = append(facts, aiFacts(*root)...)
	facts = append(facts, stealthFacts(*root)...)
	facts = append(facts, pinFacts(*root)...)
	facts = append(facts, Fact{Chore: "dependencies", Name: "vulnerabilities, outdated modules", Status: "info",
		Note: "run govulncheck, npm audit and go list -m -u (chore-dependency-update quick check)"})

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(facts)
		return
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "CHORE\tWHAT\tREPO\tUPSTREAM\tSTATUS\tNOTE")
	for _, f := range facts {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", f.Chore, f.Name, dash(f.Repo), dash(f.Upstream), f.Status, f.Note)
	}
	_ = w.Flush()
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// versionStatus fills Status from comparing the repo's version with
// upstream's: "newer upstream", "same", or "differs" when the repo is ahead
// (a pin from another line, or an upstream lookup that picked the wrong
// release; either way worth a look).
func versionStatus(f Fact, have, upstream string, less func(a, b string) bool) Fact {
	switch {
	case less(have, upstream):
		f.Status = "newer upstream"
	case less(upstream, have):
		f.Status = "differs"
		if f.Note == "" {
			f.Note = "the repo is ahead of upstream"
		}
	default:
		f.Status = "same"
	}
	return f
}

// compare fills Status from a yes/no comparison.
func compare(f Fact, newer bool) Fact {
	if newer {
		f.Status = "newer upstream"
	} else {
		f.Status = "same"
	}
	return f
}

func failed(f Fact, err error) Fact {
	f.Status, f.Note = "error", err.Error()
	return f
}

// --- Jellyfin Bridge ---

func bridgeFacts(root string) []Fact {
	serverVersion, err := grepConst(filepath.Join(root, "internal/jellyfinbridge/server.go"), `const ServerVersion = "([^"]+)"`)
	if err != nil {
		return []Fact{failed(Fact{Chore: "jellyfin-bridge", Name: "ServerVersion"}, err)}
	}
	webMajor, err := grepConst(filepath.Join(root, "internal/jellyfinweb/updater.go"), `const SupportedMajor = (\d+)`)
	if err != nil {
		return []Fact{failed(Fact{Chore: "jellyfin-bridge", Name: "SupportedMajor"}, err)}
	}
	facts := []Fact{}
	for _, r := range []struct{ name, repo, have string }{
		{"Jellyfin server (ServerVersion)", "jellyfin/jellyfin", serverVersion},
		{"jellyfin-web (SupportedMajor)", "jellyfin/jellyfin-web", webMajor},
		{"Jellyfin Android TV", "jellyfin/jellyfin-androidtv", ""},
	} {
		f := Fact{Chore: "jellyfin-bridge", Name: r.name, Repo: r.have}
		tag, date, err := latestRelease(r.repo)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Upstream = tag + " (" + date + ")"
		switch {
		case r.have == "":
			f.Status, f.Note = "info", "compare with CHORES.md"
		case r.name == "jellyfin-web (SupportedMajor)":
			f = compare(f, versionLess(r.have, tag) && majorOf(tag) != majorOf(r.have))
		default:
			f = versionStatus(f, r.have, tag, versionLess)
		}
		facts = append(facts, f)
	}
	return facts
}

// --- TRaSH / Sonarr / Radarr parity ---

func arrFacts(root string) []Fact {
	facts := []Fact{}
	bundle, err := bundleCommit(filepath.Join(root, "internal/trash/bundle/trash-guides.tar.gz"))
	f := Fact{Chore: "arr-parity", Name: "TRaSH-Guides commit", Repo: short(bundle)}
	if err != nil {
		facts = append(facts, failed(f, err))
	} else if sha, date, err := latestCommit("TRaSH-Guides/Guides", "master"); err != nil {
		facts = append(facts, failed(f, err))
	} else {
		f.Upstream = short(sha) + " (" + date + ")"
		facts = append(facts, compare(f, sha != bundle))
	}
	for _, app := range []struct{ name, repo string }{{"sonarr", "Sonarr/Sonarr"}, {"radarr", "Radarr/Radarr"}} {
		f := Fact{Chore: "arr-parity", Name: app.name + " oracle"}
		oracle, commit, err := fixtureInfo(filepath.Join(root, "internal/arr/testdata/parity", app.name+".json.gz"))
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Repo = oracle
		if commit != bundle {
			f.Note = "fixture TRaSH commit " + short(commit) + " differs from the bundle"
		}
		tag, date, err := latestRelease(app.repo)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Upstream = tag + " (" + date + ")"
		facts = append(facts, versionStatus(f, lastField(oracle), tag, versionLess))
	}
	return facts
}

func bundleCommit(path string) (string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer fh.Close()
	gz, err := gzip.NewReader(fh)
	if err != nil {
		return "", err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return "", fmt.Errorf("json/COMMIT not found in %s", path)
		}
		if h.Name == "json/COMMIT" {
			b, err := io.ReadAll(tr)
			return strings.TrimSpace(string(b)), err
		}
	}
}

func fixtureInfo(path string) (oracle, commit string, err error) {
	fh, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer fh.Close()
	gz, err := gzip.NewReader(fh)
	if err != nil {
		return "", "", err
	}
	var fx struct {
		OracleVersion string `json:"oracleVersion"`
		TrashCommit   string `json:"trashCommit"`
	}
	if err := json.NewDecoder(gz).Decode(&fx); err != nil {
		return "", "", err
	}
	return fx.OracleVersion, fx.TrashCommit, nil
}

// --- nntppool ---

func nntppoolFacts(root string) []Fact {
	f := Fact{Chore: "nntppool", Name: "nntppool version"}
	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return []Fact{failed(f, err)}
	}
	m := regexp.MustCompile(`github\.com/javi11/nntppool(?:/v\d+)? (v[0-9][^\s]*)`).FindSubmatch(gomod)
	if m == nil {
		return []Fact{failed(f, fmt.Errorf("go.mod does not require nntppool"))}
	}
	have := string(m[1])
	if regexp.MustCompile(`(?m)^replace github\.com/javi11/nntppool`).Match(gomod) {
		f.Name = "nntppool fork base"
	}
	var newest []string
	for major := 1; major < 50; major++ {
		mod := "github.com/javi11/nntppool"
		if major > 1 {
			mod += "/v" + strconv.Itoa(major)
		}
		versions, err := proxyVersions(mod)
		if err != nil {
			return []Fact{failed(f, err)}
		}
		if len(versions) == 0 {
			if major == 1 {
				continue // v1 was never published
			}
			break
		}
		if v := highestRelease(versions); v != "" {
			newest = append(newest, v)
		}
	}
	return []Fact{nntppoolCompare(f, have, newest)}
}

// nntppoolCompare compares the repo's version with the newest release of its
// own major; newer majors are a migration, not an update, so they go in the
// note.
func nntppoolCompare(f Fact, have string, newestPerMajor []string) Fact {
	f.Repo = have
	same := ""
	var later []string
	for _, v := range newestPerMajor {
		switch {
		case majorOf(v) == majorOf(have):
			same = v
		case majorOf(v) > majorOf(have):
			later = append(later, v)
		}
	}
	if same == "" {
		return failed(f, fmt.Errorf("the module proxy lists no v%d release", majorOf(have)))
	}
	f.Upstream = same
	f = versionStatus(f, have, same, versionLess)
	if len(later) > 0 {
		note := "newer major " + strings.Join(later, ", ") + ": a migration, see the chore-nntppool-sync skill"
		if f.Note != "" {
			note = f.Note + "; " + note
		}
		f.Note = note
	}
	return f
}

// highestRelease returns the highest version that is not a pre-release.
func highestRelease(versions []string) string {
	best := ""
	for _, v := range versions {
		if strings.Contains(v, "-") {
			continue
		}
		if best == "" || versionLess(best, v) {
			best = v
		}
	}
	return best
}

func proxyVersions(module string) ([]string, error) {
	resp, err := client.Get(goProxy + strings.ToLower(module) + "/@v/list")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("module proxy %s: %s", module, resp.Status)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(b)), nil
}

// --- AI defaults ---

func aiFacts(root string) []Fact {
	f := Fact{Chore: "ai-models", Name: "default models", Status: "info",
		Note: "check each on the provider's deprecation page"}
	b, err := os.ReadFile(filepath.Join(root, "services/metadata/gemini_client.go"))
	if err != nil {
		return []Fact{failed(f, err)}
	}
	src := strings.ReplaceAll(string(b), "\r\n", "\n")
	start := strings.Index(src, "func (c *geminiClient) defaultModel() string {")
	if start < 0 {
		return []Fact{failed(f, fmt.Errorf("defaultModel() not found"))}
	}
	body := src[start:]
	if end := strings.Index(body, "\n}\n"); end >= 0 {
		body = body[:end]
	}
	models := []string{}
	for _, m := range regexp.MustCompile(`return "([^"]+)"`).FindAllStringSubmatch(body, -1) {
		models = append(models, m[1])
	}
	f.Repo = strings.Join(models, ", ")
	return []Fact{f}
}

// --- Stealth proxy (user-agent versions + fingerprint runtime) ---

func stealthFacts(root string) []Fact {
	facts := []Fact{}
	for _, r := range []struct{ name, pattern, repo string }{
		{"Prowlarr UA version", `DefaultProwlarrUserAgent\s*=\s*"Prowlarr/([0-9.]+)`, "Prowlarr/Prowlarr"},
		{"Radarr UA version", `DefaultRadarrUserAgent\s*=\s*"Radarr/([0-9.]+)`, "Radarr/Radarr"},
	} {
		f := Fact{Chore: "stealth-proxy", Name: r.name}
		have, err := grepConst(filepath.Join(root, "config/settings.go"), r.pattern)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Repo = have
		tag, date, err := latestRelease(r.repo)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Upstream = tag + " (" + date + ")"
		facts = append(facts, versionStatus(f, have, tag, versionLess))
	}
	// The User-Agent's OS must be the reference stack's: that OS ships the
	// OpenSSL behind the JA4 (golden.json records the real instance's).
	for _, r := range []struct{ name, pattern string }{
		{"Prowlarr UA OS vs reference", `DefaultProwlarrUserAgent\s*=\s*"Prowlarr/[0-9.]+ \(([^)]*)\)`},
		{"Radarr UA OS vs reference", `DefaultRadarrUserAgent\s*=\s*"Radarr/[0-9.]+ \(([^)]*)\)`},
	} {
		facts = append(facts, uaOSFact(root, r.name, r.pattern))
	}
	tlsFact := Fact{Chore: "stealth-proxy", Name: "proxy TLS runtime"}
	ossl, err := grepConst(filepath.Join(root, "Dockerfile"), `STEALTH_OPENSSL_VERSION=([0-9.]+)`)
	if err != nil {
		return append(facts, failed(tlsFact, err))
	}
	facts = append(facts, Fact{
		Chore: "stealth-proxy", Name: "proxy TLS runtime", Repo: "OpenSSL " + ossl + " / .NET 10",
		Status: "info",
		Note:   "must match the reference stack's OpenSSL minor (tools/stealthfp/reference.sh shows it), not just newest; verify with tools/stealthfp after any bump",
	})
	return facts
}

// uaOSFact compares a default User-Agent's OS with golden's userAgentOS.
func uaOSFact(root, name, pattern string) Fact {
	f := Fact{Chore: "stealth-proxy", Name: name}
	have, err := grepConst(filepath.Join(root, "config/settings.go"), pattern)
	if err != nil {
		return failed(f, err)
	}
	ref, err := grepConst(filepath.Join(root, "tools/stealthfp/golden.json"), `"userAgentOS":\s*"([^"]*)"`)
	if err != nil {
		return failed(f, err)
	}
	f.Repo, f.Upstream, f.Status = have, ref+" (golden)", "same"
	if osLine(have) != osLine(ref) {
		f.Status, f.Note = "differs", "the User-Agent names another OS than the instance golden was captured from"
	}
	return f
}

// osLine trims "alpine 3.24.4" to "alpine 3.24".
func osLine(s string) string {
	name, version, _ := strings.Cut(strings.ToLower(strings.TrimSpace(s)), " ")
	if parts := strings.Split(version, "."); len(parts) > 2 {
		version = strings.Join(parts[:2], ".")
	}
	return name + " " + version
}

// --- helpers ---

func grepConst(path, pattern string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	m := regexp.MustCompile(pattern).FindSubmatch(b)
	if m == nil {
		return "", fmt.Errorf("%s: %s not found", path, pattern)
	}
	return string(m[1]), nil
}
