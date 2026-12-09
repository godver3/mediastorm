package jellyfinweb

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ulikunitz/xz"
)

// fakeRelease is a jellyfin-web package as Jellyfin publishes it.
type fakeRelease struct {
	files map[string]string // below usr/share/jellyfin/web/
	// tamper changes the package after it was signed or summed.
	extraUnlisted bool   // a web file md5sums does not list
	badSum        bool   // a file whose content differs from its sum
	unsafePath    bool   // a ../ entry
	backslashPath bool   // a ..\ entry (a path separator on Windows)
	symlink       bool   // a link to a file outside the web client
	unsigned      bool   // no _gpgorigin
	swapped       bool   // control and data archives under each other's names
	pkgName       string // control's Package (default jellyfin-web)
	pkgVersion    string // control's Version (default <release>+deb12)
}

type tarEntry struct{ name, body, link string }

func xzTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg}
		switch {
		case strings.HasSuffix(e.name, "/"):
			h = &tar.Header{Name: e.name, Mode: 0o755, Typeflag: tar.TypeDir}
		case e.link != "":
			h = &tar.Header{Name: e.name, Mode: 0o777, Linkname: e.link, Typeflag: tar.TypeSymlink}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w, err := xz.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func arMember(name string, data []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%-16s%-12s%-6s%-6s%-8s%-10d`\n", name, "0", "0", "0", "100644", len(data))
	b.Write(data)
	if len(data)%2 == 1 {
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// build makes the package of release version, signed by signer.
func (r fakeRelease) build(t *testing.T, signer *openpgp.Entity, version string) []byte {
	t.Helper()
	names := make([]string, 0, len(r.files))
	for name := range r.files {
		names = append(names, name)
	}
	sort.Strings(names)
	var sums strings.Builder
	data := []tarEntry{{name: "./"}, {name: "./usr/"}, {name: "./usr/share/"}, {name: "./usr/share/doc/jellyfin-web/copyright", body: "GPL"}, {name: "./usr/share/jellyfin/web/"}}
	for _, name := range names {
		body := r.files[name]
		sum := md5.Sum([]byte(body))
		fmt.Fprintf(&sums, "%s  %s%s\n", hex.EncodeToString(sum[:]), webPrefix, name)
		if r.badSum && name == "index.html" {
			body += "<script>evil()</script>"
		}
		data = append(data, tarEntry{name: "./" + webPrefix + name, body: body})
	}
	if r.extraUnlisted {
		data = append(data, tarEntry{name: "./" + webPrefix + "extra.js", body: "x"})
	}
	if r.unsafePath {
		data = append(data, tarEntry{name: "./" + webPrefix + "../../../../etc/evil", body: "x"})
	}
	if r.backslashPath {
		data = append(data, tarEntry{name: "./" + webPrefix + `a\..\..\evil`, body: "x"})
	}
	if r.symlink {
		data = append(data, tarEntry{name: "./" + webPrefix + "passwd", link: "/etc/passwd"})
	}
	data = append(data, tarEntry{name: "./" + webPrefix + "config.json", body: "{}"}) // a conffile: no sum
	pkgName, pkgVersion := "jellyfin-web", version+"+deb12"
	if r.pkgName != "" {
		pkgName = r.pkgName
	}
	if r.pkgVersion != "" {
		pkgVersion = r.pkgVersion
	}
	controlFile := "Package: " + pkgName + "\nVersion: " + pkgVersion + "\nArchitecture: all\nDescription: Jellyfin web client\n Version: 1.0 (a continuation line, not a field)\n"
	control := xzTar(t, []tarEntry{{name: "./control", body: controlFile}, {name: "./md5sums", body: sums.String()}, {name: "./conffiles", body: "/" + webPrefix + "config.json\n"}})
	dataTar := xzTar(t, data)
	debianBinary := []byte("2.0\n")
	var signature bytes.Buffer
	if err := openpgp.DetachSign(&signature, signer, joined(debianBinary, control, dataTar), nil); err != nil {
		t.Fatal(err)
	}
	controlName, dataName := "control.tar.xz", "data.tar.xz"
	if r.swapped {
		controlName, dataName = dataName, controlName
	}
	var deb bytes.Buffer
	deb.WriteString("!<arch>\n")
	deb.Write(arMember("debian-binary", debianBinary))
	deb.Write(arMember(controlName, control))
	deb.Write(arMember(dataName, dataTar))
	if !r.unsigned {
		deb.Write(arMember("_gpgorigin", signature.Bytes()))
	}
	return deb.Bytes()
}

func joined(parts ...[]byte) *bytes.Reader { return bytes.NewReader(bytes.Join(parts, nil)) }

// fakeRepo serves releases like repo.jellyfin.org's stable folder.
type fakeRepo struct {
	releases  map[string][]byte // version -> package
	downloads atomic.Int32
	down      atomic.Bool // answers 503
}

func (f *fakeRepo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.down.Load() {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/stable/")
	if path == "" {
		fmt.Fprint(w, `<a href="../">../</a>`)
		for version := range f.releases {
			fmt.Fprintf(w, `<a href="v%s/">v%s/</a>`, version, version)
		}
		fmt.Fprint(w, `<a href="v10.11.11/">v10.11.11/</a><a href="v13.0/">v13.0/</a>`)
		return
	}
	for version, pkg := range f.releases {
		switch path {
		case "v" + version + "/amd64/":
			fmt.Fprintf(w, `<a href="jellyfin-server_%[1]s%%2Bdeb12_amd64.deb">x</a><a href="jellyfin-web_%[1]s%%2Bdeb13_all.deb">x</a><a href="jellyfin-web_%[1]s%%2Bdeb12_all.deb">x</a>`, version)
			return
		case "v" + version + "/amd64/jellyfin-web_" + version + "+deb12_all.deb":
			f.downloads.Add(1)
			_, _ = w.Write(pkg)
			return
		}
	}
	http.NotFound(w, r)
}

func newTestUpdater(t *testing.T, repo *fakeRepo, signer *openpgp.Entity) *Updater {
	t.Helper()
	srv := httptest.NewServer(repo)
	t.Cleanup(srv.Close)
	u, err := New(filepath.Join(t.TempDir(), "jellyfin-web"))
	if err != nil {
		t.Fatal(err)
	}
	u.repository = srv.URL + "/stable/"
	u.keyring = openpgp.EntityList{signer}
	return u
}

func testSigner(t *testing.T) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity("test", "", "test@example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

var webFiles = map[string]string{"index.html": "<html>12</html>", "main.js": "console.log(1)", "themes/dark/theme.css": "body{}"}

func rootEntries(t *testing.T, u *Updater) string {
	t.Helper()
	entries, _ := os.ReadDir(u.root)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

func TestUpdateInstallsTheNewestSupportedRelease(t *testing.T) {
	signer := testSigner(t)
	repo := &fakeRepo{releases: map[string][]byte{
		"12.3": fakeRelease{files: webFiles}.build(t, signer, "12.3"),
		"12.4": fakeRelease{files: map[string]string{"index.html": "<html>12.4</html>", "main.js": "2", "old-chunk.js": "old"}}.build(t, signer, "12.4"),
	}}
	u := newTestUpdater(t, repo, signer)
	if u.Dir() != "" || u.Dirs() != nil {
		t.Fatal("a copy before the first update")
	}
	if err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	dir := u.Dir()
	if filepath.Base(dir) != "12.4" {
		t.Fatalf("serving %q, want 12.4 (13.0 is another major, 10.11 older)", dir)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "index.html")); string(got) != "<html>12.4</html>" {
		t.Fatalf("index.html %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "..", "..", "usr")); err == nil {
		t.Fatal("files outside the web client were extracted")
	}
	if s := u.Status(); s.Installed != "12.4" || s.Latest != "12.4" || s.Error != "" || s.CheckedAt.IsZero() || s.Running {
		t.Fatalf("status %+v", s)
	}

	// Up to date: nothing is downloaded again.
	if err := u.Update(context.Background()); err != nil || repo.downloads.Load() != 1 {
		t.Fatalf("second check: %v, %d downloads", err, repo.downloads.Load())
	}

	// A new release replaces it; the previous one is kept (and offered after
	// the version served), older ones and leftovers go.
	repo.releases["12.5"] = fakeRelease{files: webFiles}.build(t, signer, "12.5")
	for _, leftover := range []string{"12.1", ".staging-123", ".download-456"} {
		if err := os.MkdirAll(filepath.Join(u.root, leftover), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := u.Update(context.Background()); err != nil || filepath.Base(u.Dir()) != "12.5" {
		t.Fatalf("update to 12.5: %v, serving %q", err, u.Dir())
	}
	if got := rootEntries(t, u); got != "12.4 12.5 current" {
		t.Fatalf("kept %q, want 12.4 12.5 current", got)
	}
	if dirs := u.Dirs(); len(dirs) != 2 || filepath.Base(dirs[0]) != "12.5" || filepath.Base(dirs[1]) != "12.4" {
		t.Fatalf("dirs %v", dirs)
	}
}

// Nothing is installed from a package that fails a check; the served copy stays.
func TestUpdateRefusesBadPackages(t *testing.T) {
	signer := testSigner(t)
	for name, tc := range map[string]struct {
		release fakeRelease
		want    string
	}{
		"unsigned":          {fakeRelease{files: webFiles, unsigned: true}, "not signed"},
		"foreign key":       {fakeRelease{files: webFiles}, "bad package signature"},
		"checksum":          {fakeRelease{files: webFiles, badSum: true}, "checksum mismatch"},
		"unlisted file":     {fakeRelease{files: webFiles, extraUnlisted: true}, "extra.js is not in md5sums"},
		"path traversal":    {fakeRelease{files: webFiles, unsafePath: true}, "unsafe path"},
		"backslash path":    {fakeRelease{files: webFiles, backslashPath: true}, "unsafe path"},
		"symlink":           {fakeRelease{files: webFiles, symlink: true}, "unexpected entry"},
		"swapped members":   {fakeRelease{files: webFiles, swapped: true}, "unexpected package layout"},
		"older release":     {fakeRelease{files: webFiles, pkgVersion: "12.0+deb12"}, "not jellyfin-web 12.4"},
		"other package":     {fakeRelease{files: webFiles, pkgName: "jellyfin-server"}, "not jellyfin-web 12.4"},
		"no index.html":     {fakeRelease{files: map[string]string{"main.js": "1"}}, "no index.html"},
		"release candidate": {fakeRelease{files: webFiles, pkgVersion: "12.4.1~rc1"}, "not jellyfin-web 12.4"},
	} {
		t.Run(name, func(t *testing.T) {
			key := signer
			if name == "foreign key" {
				key = testSigner(t)
			}
			repo := &fakeRepo{releases: map[string][]byte{"12.4": tc.release.build(t, key, "12.4")}}
			u := newTestUpdater(t, repo, signer)
			err := u.Update(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if u.Dir() != "" || u.Status().Error == "" {
				t.Fatalf("serving %q, status %+v", u.Dir(), u.Status())
			}
			if got := rootEntries(t, u); got != "" {
				t.Fatalf("left %q behind", got)
			}
		})
	}
}

// Versions as Debian writes them: epoch and Debian revision are not part of the release.
func TestUpstreamVersion(t *testing.T) {
	for version, want := range map[string]string{"12.4+deb12": "12.4", "1:12.4+deb13": "12.4", "12.4.1-1": "12.4.1", "12.5~rc1": "12.5", "12.4": "12.4"} {
		if got := (debControl{Version: version}).UpstreamVersion(); got != want {
			t.Errorf("UpstreamVersion(%q) = %q, want %q", version, got, want)
		}
	}
}

// A repository that is down, or serves something that is not a package,
// fails the check and leaves the served copy alone.
func TestUpdateWithBrokenRepository(t *testing.T) {
	signer := testSigner(t)
	good := fakeRelease{files: webFiles}.build(t, signer, "12.4")
	repo := &fakeRepo{releases: map[string][]byte{"12.4": good}}
	u := newTestUpdater(t, repo, signer)
	if err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}

	repo.down.Store(true)
	if err := u.Update(context.Background()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("repository down: %v", err)
	}
	repo.down.Store(false)
	for name, pkg := range map[string][]byte{
		"garbage":   []byte("<html>not found</html>"),
		"truncated": good[:len(good)/2],
		"empty":     nil,
	} {
		repo.releases["12.5"] = pkg
		if err := u.Update(context.Background()); err == nil {
			t.Fatalf("%s package installed", name)
		}
		if filepath.Base(u.Dir()) != "12.4" || u.Status().Latest != "12.5" {
			t.Fatalf("%s package: serving %q, status %+v", name, u.Dir(), u.Status())
		}
		if got := rootEntries(t, u); got != "12.4 current" {
			t.Fatalf("%s package left %q", name, got)
		}
	}
}

// "current" naming a folder that is gone (removed by hand, an interrupted
// install) counts as nothing installed, and the next check installs again.
func TestUpdateRepairsAMissingCopy(t *testing.T) {
	signer := testSigner(t)
	repo := &fakeRepo{releases: map[string][]byte{"12.4": fakeRelease{files: webFiles}.build(t, signer, "12.4")}}
	u := newTestUpdater(t, repo, signer)
	if err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(u.Dir()); err != nil {
		t.Fatal(err)
	}
	if u.Dir() != "" || u.Status().Installed != "" {
		t.Fatalf("serving a removed copy: %q", u.Dir())
	}
	if err := u.Update(context.Background()); err != nil || filepath.Base(u.Dir()) != "12.4" || repo.downloads.Load() != 2 {
		t.Fatalf("reinstall: %v, serving %q, %d downloads", err, u.Dir(), repo.downloads.Load())
	}
}

// Start reports Running at once, runs one update at a time, and ends with
// the outcome in the status.
func TestStart(t *testing.T) {
	signer := testSigner(t)
	repo := &fakeRepo{releases: map[string][]byte{"12.4": fakeRelease{files: webFiles}.build(t, signer, "12.4")}}
	u := newTestUpdater(t, repo, signer)
	u.run.Lock() // an update already running
	u.Start(time.Minute)
	if u.Status().Running {
		t.Fatal("started a second update")
	}
	u.run.Unlock()

	u.Start(time.Minute)
	if !u.Status().Running {
		t.Fatal("not running right after Start")
	}
	deadline := time.Now().Add(10 * time.Second)
	for u.Status().Running {
		if time.Now().After(deadline) {
			t.Fatal("update did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s := u.Status(); s.Installed != "12.4" || s.Error != "" {
		t.Fatalf("status %+v", s)
	}
}

func TestRetryDelay(t *testing.T) {
	for failures, want := range map[int]time.Duration{1: 15 * time.Minute, 2: 30 * time.Minute, 3: time.Hour, 6: 8 * time.Hour, 7: 16 * time.Hour, 8: 24 * time.Hour, 50: 24 * time.Hour} {
		if got := retryDelay(failures); got != want {
			t.Errorf("retryDelay(%d) = %v, want %v", failures, got, want)
		}
	}
}

func TestNoSupportedRelease(t *testing.T) {
	signer := testSigner(t)
	u := newTestUpdater(t, &fakeRepo{releases: map[string][]byte{}}, signer)
	if err := u.Update(context.Background()); err == nil || !strings.Contains(err.Error(), "12.x") {
		t.Fatalf("err = %v", err)
	}
}

func TestVersions(t *testing.T) {
	for _, bad := range []string{"", "12", "12.x", "12.04", "1.2.3.4", "-1.2", "../12.4"} {
		if _, ok := parseVersion(bad); ok {
			t.Errorf("parseVersion(%q) ok", bad)
		}
	}
	if !newer(mustParse("12.10"), mustParse("12.9")) || newer(mustParse("12.4"), mustParse("12.4.0")) || !newer(mustParse("12.4.1"), mustParse("12.4")) {
		t.Error("version order")
	}
}

// The embedded key is Jellyfin's.
func TestJellyfinTeamKey(t *testing.T) {
	keyring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(jellyfinTeamKey))
	if err != nil || len(keyring) != 1 {
		t.Fatalf("keyring: %v (%d keys)", err, len(keyring))
	}
	if got := strings.ToUpper(hex.EncodeToString(keyring[0].PrimaryKey.Fingerprint[:])); got != "4918AABC486CA052358D778D49023CD01DE21A7B" {
		t.Fatalf("fingerprint %s", got)
	}
}

// The real repository (MEDIASTORM_JELLYFIN_WEB_E2E=1): the newest 12.x release
// installs with its real signature, control file and checksums.
func TestUpdateFromJellyfinRepository(t *testing.T) {
	if os.Getenv("MEDIASTORM_JELLYFIN_WEB_E2E") == "" {
		t.Skip("set MEDIASTORM_JELLYFIN_WEB_E2E=1 to download jellyfin-web from repo.jellyfin.org")
	}
	u, err := New(filepath.Join(t.TempDir(), "jellyfin-web"))
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := u.Status()
	index, err := os.ReadFile(filepath.Join(u.Dir(), "index.html"))
	if err != nil || !strings.Contains(string(index), "<html") || !strings.HasPrefix(s.Installed, "12.") {
		t.Fatalf("status %+v, index.html %d bytes (%v)", s, len(index), err)
	}
	if got := rootEntries(t, u); got != s.Installed+" current" {
		t.Fatalf("left %q", got)
	}
	t.Logf("installed jellyfin-web %s into %s", s.Installed, u.Dir())
}
