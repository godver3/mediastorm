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

// --- Image pins: backend/Dockerfile and the Windows runtime lock ---
//
// Everything the image downloads or builds from is pinned by version, commit
// or digest; nothing moves those pins but a person. These rows show how far
// each pin is behind its own line (same major/minor where the line matters),
// and whether the Windows package pins the same tools as the image.

const pinChore = "image-pins"

// releasePins are Dockerfile ARGs pinned to a GitHub release of the tool.
var releasePins = []struct{ name, arg, repo, note string }{
	{"ccextractor", "CCEXTRACTOR_VERSION", "CCExtractor/ccextractor", "also pinned in windows/dependencies.lock"},
	{"GPAC (for ccextractor)", "GPAC_VERSION", "gpac/gpac", "pinned by tag only, no checksum; parses MP4 for ccextractor - check its advisories"},
	{"yt-dlp", "YTDLP_VERSION", "yt-dlp/yt-dlp", "direct image builds use this default; upstream's release pipeline (not in this repo) may pass a newer one"},
	{"deno (for yt-dlp)", "DENO_VERSION", "denoland/deno", "per-arch checksums in the Dockerfile"},
}

// sameLinePins must stay on their line: jellyfin-ffmpeg's .deb name carries
// the major, comskip links a minimal FFmpeg 5.1, the stealth proxy must stay
// on the reference stack's OpenSSL minor.
var sameLinePins = []struct{ name, arg, repo, tagPrefix, note string }{
	{"jellyfin-ffmpeg (amd64)", "JELLYFIN_FFMPEG_VERSION", "jellyfin/jellyfin-ffmpeg", "v", "newest of the same minor; a new major changes the .deb name (jellyfin-ffmpeg7_...)"},
	{"FFmpeg for comskip", "COMSKIP_FFMPEG_VERSION", "FFmpeg/FFmpeg", "n", "newest of the same minor; comskip's configure line is tied to this API; point releases carry security fixes"},
	{"OpenSSL (stealth proxy)", "STEALTH_OPENSSL_VERSION", "openssl/openssl", "openssl-", "newest of the same minor: the minor must match the stealth reference stack (chore-stealth-proxy-refresh); after any bump run tools/stealthfp/verify-live.sh"},
}

func pinFacts(root string) []Fact {
	dockerfile := filepath.Join(root, "Dockerfile")
	b, err := os.ReadFile(dockerfile)
	if err != nil {
		return []Fact{failed(Fact{Chore: pinChore, Name: "backend/Dockerfile"}, err)}
	}
	args := dockerfileArgs(string(b))
	var facts []Fact

	for _, p := range sameLinePins {
		facts = append(facts, sameLineFact(p.name, args[p.arg], p.arg, p.repo, p.tagPrefix, p.note))
	}
	if tag, date, err := latestRelease("jellyfin/jellyfin-ffmpeg"); err == nil && majorOf(tag) != majorOf(args["JELLYFIN_FFMPEG_VERSION"]) {
		facts[0].Note += fmt.Sprintf("; newest major: %s (%s)", tag, date)
	}

	for _, p := range releasePins {
		f := Fact{Chore: pinChore, Name: p.name, Repo: args[p.arg], Note: p.note}
		if f.Repo == "" {
			facts = append(facts, failed(f, fmt.Errorf("ARG %s not found in the Dockerfile", p.arg)))
			continue
		}
		tag, date, err := latestRelease(p.repo)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Upstream = tag + " (" + date + ")"
		facts = append(facts, versionStatus(f, f.Repo, tag, pinLess))
	}

	facts = append(facts, comskipFact(args["COMSKIP_COMMIT"]))
	facts = append(facts, btbnFact(args["BTBN_FFMPEG_RELEASE"], time.Now()))

	froms := dockerfileFroms(string(b))
	facts = append(facts, goImageFact(root, froms))
	facts = append(facts, baseImageFacts(froms)...)
	facts = append(facts, debianFact(froms))
	facts = append(facts, nodeLineFact(froms))

	pip := pipPins(string(b))
	for _, name := range sortedKeys(pip) {
		f := Fact{Chore: pinChore, Name: "pip " + name, Repo: pip[name]}
		latest, err := pypiLatest(name)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Upstream = latest
		facts = append(facts, versionStatus(f, f.Repo, latest, pinLess))
	}

	facts = append(facts, windowsFacts(root, args, pip)...)
	return facts
}

// dockerfileArgs returns the default of every `ARG NAME=value`; the first
// definition of a name wins.
func dockerfileArgs(dockerfile string) map[string]string {
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\s*ARG\s+([A-Za-z0-9_]+)=(\S*)`).FindAllStringSubmatch(dockerfile, -1) {
		if _, ok := out[m[1]]; !ok {
			out[m[1]] = strings.Trim(m[2], `"`)
		}
	}
	return out
}

// imageRef is a parsed FROM reference.
type imageRef struct {
	Image, Tag, Digest string
}

func (r imageRef) String() string {
	if r.Tag == "" {
		return r.Image
	}
	return r.Image + ":" + r.Tag
}

// hubName is the Docker Hub repository name ("library/debian"), or "" when
// the image lives on another registry.
func (r imageRef) hubName() string {
	name := r.Image
	for _, p := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		name = strings.TrimPrefix(name, p)
	}
	first, _, found := strings.Cut(name, "/")
	if found && (strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost") {
		return ""
	}
	if !found {
		name = "library/" + name
	}
	return name
}

func parseImageRef(s string) imageRef {
	var r imageRef
	s, r.Digest, _ = strings.Cut(s, "@")
	slash := strings.LastIndex(s, "/")
	if colon := strings.LastIndex(s, ":"); colon > slash {
		r.Image, r.Tag = s[:colon], s[colon+1:]
	} else {
		r.Image = s
		if r.Digest == "" {
			r.Tag = "latest"
		}
	}
	return r
}

// dockerfileFroms returns the external images the Dockerfile builds FROM, in
// order, without stage references.
func dockerfileFroms(dockerfile string) []imageRef {
	stages := map[string]bool{}
	var out []imageRef
	re := regexp.MustCompile(`(?mi)^FROM\s+(?:--platform=\S+\s+)?(\S+)(?:\s+AS\s+(\S+))?`)
	for _, m := range re.FindAllStringSubmatch(strings.ReplaceAll(dockerfile, "\r", ""), -1) {
		if !stages[m[1]] && !strings.Contains(m[1], "$") {
			out = append(out, parseImageRef(m[1]))
		}
		if m[2] != "" {
			stages[m[2]] = true
		}
	}
	return out
}

// pinLess compares versions like versionLess, but keeps a Debian-style
// package revision ("7.1.4-3" < "7.1.4-10") and ignores a tag prefix.
func pinLess(a, b string) bool {
	norm := func(v string) string {
		v = strings.TrimPrefix(strings.TrimSpace(v), "v")
		if i := strings.LastIndex(v, "-"); i > 0 && regexp.MustCompile(`^\d+$`).MatchString(v[i+1:]) {
			v = v[:i] + "." + v[i+1:]
		}
		return v
	}
	return versionLess(norm(a), norm(b))
}

// newestPatch picks the highest final release "<prefix><minor>.N" (optionally
// with a numeric package revision "-R") from tag names; pre-releases
// ("-beta1", "-rc1") and bare "<prefix><minor>" tags don't count.
func newestPatch(tags []string, prefix, minor string) string {
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(prefix+minor+".") + `\d+(-\d+)?$`)
	best := ""
	for _, t := range tags {
		if re.MatchString(t) && (best == "" || pinLess(strings.TrimPrefix(best, prefix), strings.TrimPrefix(t, prefix))) {
			best = t
		}
	}
	return best
}

func minorOf(v string) string {
	p := versionParts(v)
	if len(p) < 2 {
		return ""
	}
	return fmt.Sprintf("%d.%d", p[0], p[1])
}

func sameLineFact(name, have, arg, repo, tagPrefix, note string) Fact {
	f := Fact{Chore: pinChore, Name: name, Repo: have, Note: note}
	if have == "" {
		return failed(f, fmt.Errorf("ARG %s not found in the Dockerfile", arg))
	}
	minor := minorOf(have)
	tags, err := matchingTags(repo, tagPrefix+minor+".")
	if err != nil {
		return failed(f, err)
	}
	return sameLineCompare(f, tags, tagPrefix, minor)
}

func sameLineCompare(f Fact, tags []string, tagPrefix, minor string) Fact {
	newest := strings.TrimPrefix(newestPatch(tags, tagPrefix, minor), tagPrefix)
	if newest == "" {
		return failed(f, fmt.Errorf("no %s%s.x release tags", tagPrefix, minor))
	}
	f.Upstream = newest + " (newest " + minor + ".x)"
	return versionStatus(f, f.Repo, newest, pinLess)
}

func comskipFact(commit string) Fact {
	f := Fact{Chore: pinChore, Name: "comskip commit", Repo: short(commit), Note: "erikkaashoek/Comskip has no releases; read the commits since the pin"}
	if commit == "" {
		return failed(f, fmt.Errorf("ARG COMSKIP_COMMIT not found in the Dockerfile"))
	}
	sha, date, err := latestCommit("erikkaashoek/Comskip", "HEAD")
	if err != nil {
		return failed(f, err)
	}
	f.Upstream = short(sha) + " (" + date + ")"
	return compare(f, !strings.HasPrefix(sha, commit) && !strings.HasPrefix(commit, sha))
}

// btbnFact shows the age of the BtbN monthly build used on arm64 (and on
// Windows). BtbN keeps each month's last build for two years.
func btbnFact(release string, now time.Time) Fact {
	f := Fact{Chore: pinChore, Name: "BtbN FFmpeg build (arm64)", Repo: release, Status: "info",
		Note: "monthly durable build, kept two years by BtbN; refresh together with jellyfin-ffmpeg"}
	if release == "" {
		return failed(f, fmt.Errorf("ARG BTBN_FFMPEG_RELEASE not found in the Dockerfile"))
	}
	m := regexp.MustCompile(`(\d{4}-\d{2}-\d{2})`).FindString(release)
	if t, err := time.Parse("2006-01-02", m); err == nil {
		days := int(now.Sub(t).Hours() / 24)
		f.Upstream = fmt.Sprintf("%d days old", days)
		if days > 180 {
			// Age only: there is no upstream lookup here, so this stays
			// "info" and says what to do.
			f.Note = "over six months old: pick a newer monthly build; " + f.Note
		}
	}
	return f
}

func goImageFact(root string, froms []imageRef) Fact {
	f := Fact{Chore: pinChore, Name: "Go (golang image)"}
	for _, r := range froms {
		if r.hubName() == "library/golang" {
			f.Repo = strings.SplitN(r.Tag, "-", 2)[0]
			break
		}
	}
	if f.Repo == "" {
		return failed(f, fmt.Errorf("no golang image in the Dockerfile"))
	}
	if mod, err := grepConst(filepath.Join(root, "go.mod"), `(?m)^go ([0-9.]+)`); err == nil && mod != f.Repo {
		f.Note = "go.mod says go " + mod + "; "
	}
	f.Note += "move the image tag and go.mod's go line together; patch releases carry stdlib security fixes (govulncheck)"
	newest, err := goLatestPatch(minorOf(f.Repo))
	if err != nil {
		return failed(f, err)
	}
	f.Upstream = newest + " (newest " + minorOf(f.Repo) + ".x)"
	return versionStatus(f, f.Repo, newest, versionLess)
}

// baseImageFacts compares each digest-pinned Docker Hub image with the
// digest its tag points at today: a moved tag means rebuilt base layers
// (usually distribution security updates). The same tag pinned to different
// digests in different stages is reported too.
func baseImageFacts(froms []imageRef) []Fact {
	var facts []Fact
	digests := map[string][]string{}
	var order []imageRef
	for _, r := range froms {
		key := r.String()
		if _, ok := digests[key]; !ok {
			order = append(order, r)
			digests[key] = nil
		}
		if r.Digest != "" && !contains(digests[key], r.Digest) {
			digests[key] = append(digests[key], r.Digest)
		}
	}
	for _, r := range order {
		f := Fact{Chore: pinChore, Name: "image " + r.String()}
		switch {
		case len(digests[r.String()]) > 1:
			f.Repo, f.Status = fmt.Sprintf("%d digests", len(digests[r.String()])), "differs"
			f.Note = "stages pin the same tag to different digests: one was missed in a bump"
			facts = append(facts, f)
			continue
		case r.Digest == "":
			f.Repo, f.Status, f.Note = "tag only", "info", "not pinned by digest: builds take whatever the tag points at; pinning it is worth proposing"
			facts = append(facts, f)
			continue
		case r.Tag == "":
			f.Repo, f.Status, f.Note = "@"+short(strings.TrimPrefix(r.Digest, "sha256:")), "info", "pinned by digest without a tag: nothing to compare with"
			facts = append(facts, f)
			continue
		}
		f.Repo = "@" + short(strings.TrimPrefix(r.Digest, "sha256:"))
		hub := r.hubName()
		if hub == "" {
			f.Status, f.Note = "info", "registry not looked up"
			facts = append(facts, f)
			continue
		}
		digest, updated, err := dockerHubTag(hub, r.Tag)
		if err != nil {
			facts = append(facts, failed(f, err))
			continue
		}
		f.Upstream = "@" + short(strings.TrimPrefix(digest, "sha256:")) + " (" + updated + ")"
		if digest != r.Digest {
			f.Note = "the tag moved since the pin: rebuilt base, usually security updates"
		}
		facts = append(facts, compare(f, digest != r.Digest))
	}
	return facts
}

// debianFact compares the Debian release the images build on with the
// current stable and says how long it is supported.
func debianFact(froms []imageRef) Fact {
	f := Fact{Chore: pinChore, Name: "Debian release (base images)"}
	codename := ""
	for _, r := range froms {
		for _, c := range []string{"bookworm", "trixie", "forky", "bullseye"} {
			if strings.Contains(r.Tag, c) {
				codename = c
				break
			}
		}
		if codename != "" {
			break
		}
	}
	if codename == "" {
		return failed(f, fmt.Errorf("no Debian codename in the image tags"))
	}
	cycles, err := eolCycles("debian")
	if err != nil {
		return failed(f, err)
	}
	return debianCompare(f, codename, cycles, time.Now())
}

func debianCompare(f Fact, codename string, cycles []eolCycle, now time.Time) Fact {
	var have, newest *eolCycle
	for i := range cycles {
		if newest == nil && cycles[i].releasedBy(now) {
			newest = &cycles[i]
		}
		if strings.EqualFold(cycles[i].Codename, codename) {
			have = &cycles[i]
		}
	}
	if have == nil || newest == nil {
		return failed(f, fmt.Errorf("endoflife.date has no Debian %s", codename))
	}
	f.Repo = fmt.Sprintf("%s (%s)", codename, have.cycle())
	f.Upstream = fmt.Sprintf("%s (%s)", strings.ToLower(newest.Codename), newest.cycle())
	f.Note = fmt.Sprintf("%s: regular security support until %s, LTS until %s; moving the base is a decision, not a bump",
		codename, supportDate(have.Support), eolDate(have.EOL))
	return compare(f, have.cycle() != newest.cycle())
}

// nodeLineFact reports the support end of the web builder's Node.js line.
func nodeLineFact(froms []imageRef) Fact {
	f := Fact{Chore: pinChore, Name: "Node.js line (web builder)"}
	line := 0
	for _, r := range froms {
		if r.hubName() == "library/node" {
			line = majorOf(r.Tag)
			break
		}
	}
	if line == 0 {
		return failed(f, fmt.Errorf("no node image in the Dockerfile"))
	}
	cycles, err := eolCycles("nodejs")
	if err != nil {
		return failed(f, err)
	}
	return nodeCompare(f, line, cycles, time.Now())
}

func nodeCompare(f Fact, line int, cycles []eolCycle, now time.Time) Fact {
	f.Repo = fmt.Sprintf("node %d", line)
	newestLTS := ""
	for _, c := range cycles {
		if newestLTS == "" && c.releasedBy(now) && isLTS(c.LTS, now) {
			newestLTS = c.cycle()
		}
	}
	for _, c := range cycles {
		if majorOf(c.cycle()) != line {
			continue
		}
		eol := asDate(c.EOL)
		f.Upstream, f.Status = "EOL "+dash(eol), "info"
		if newestLTS != "" && newestLTS != c.cycle() {
			f.Upstream += ", newest LTS " + newestLTS
		}
		if t, err := time.Parse("2006-01-02", eol); err == nil && t.Sub(now) < 180*24*time.Hour {
			f.Status, f.Note = "newer upstream", "support ends within six months: move the web builder to the next LTS line"
		}
		return f
	}
	return failed(f, fmt.Errorf("endoflife.date has no Node.js %d", line))
}

// pipPins returns the name==version pins of the Dockerfile's pip installs
// (continuation lines included).
func pipPins(dockerfile string) map[string]string {
	joined := regexp.MustCompile(`\\\r?\n`).ReplaceAllString(dockerfile, " ")
	out := map[string]string{}
	for _, line := range regexp.MustCompile(`(?m)^.*pip install.*$`).FindAllString(joined, -1) {
		for _, m := range regexp.MustCompile(`([A-Za-z0-9_.\-]+)==([0-9][^\s"';&]*)`).FindAllStringSubmatch(line, -1) {
			out[strings.ToLower(m[1])] = m[2]
		}
	}
	return out
}

// --- Windows package (backend/windows) ---

var windowsLines = []struct{ name, product, pattern, note string }{
	{"Windows: Python (embed)", "python", `python-(\d+\.\d+\.\d+)-embed`, "only bugfix releases ship a Windows embed zip"},
	{"Windows: PostgreSQL", "postgresql", `postgresql-(\d+\.\d+)-\d+-windows`, "EnterpriseDB binaries of the same major; minor releases carry security fixes"},
}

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
