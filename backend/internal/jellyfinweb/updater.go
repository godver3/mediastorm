// Package jellyfinweb keeps a copy of jellyfin-web (the Jellyfin web client the
// Jellyfin bridge serves at /web) up to date. mediastorm does not ship it
// (GPL-2.0); when the admin turns on automatic updates, it downloads the
// official build - the jellyfin-web Debian package Jellyfin publishes - checks
// the package's signature against the Jellyfin team's key, its name and
// version, and every file against the package's checksums, and switches to it
// without a restart.
//
// Only releases of the major version the bridge is tested with
// (SupportedMajor) are taken: a new major version may need bridge changes.
package jellyfinweb

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// SupportedMajor is the jellyfin-web major version the bridge is tested with;
// later majors are not installed automatically.
const SupportedMajor = 12

// DefaultRepository lists Jellyfin's stable Debian packages, one folder per
// release (v12.4/amd64/jellyfin-web_12.4+deb12_all.deb).
const DefaultRepository = "https://repo.jellyfin.org/files/server/debian/stable/"

// checkInterval is how often a running server looks for a new release.
const checkInterval = 24 * time.Hour

// firstRetry is the wait after a failed check (the network not up yet, the
// repository down); it doubles with every further failure up to checkInterval.
const firstRetry = 15 * time.Minute

// maxPackageSize caps the download (jellyfin-web 12.4 is 32 MB).
const maxPackageSize = 128 << 20

// jellyfinTeamKey is the public key Jellyfin signs its packages with
// (https://repo.jellyfin.org/jellyfin_team.gpg.key, fingerprint
// 4918 AABC 486C A052 358D 778D 4902 3CD0 1DE2 1A7B).
//
//go:embed jellyfin_team.gpg.key
var jellyfinTeamKey []byte

// Status describes the managed copy for the admin page.
type Status struct {
	Installed string    `json:"installed,omitempty"` // version served, "" before the first install
	Latest    string    `json:"latest,omitempty"`    // newest SupportedMajor release at the last check
	CheckedAt time.Time `json:"checkedAt,omitzero"`
	Error     string    `json:"error,omitempty"` // of the last check
	Running   bool      `json:"running"`
	Major     int       `json:"major"`
}

// Updater installs jellyfin-web releases below a directory: one folder per
// version and a "current" file naming the one served.
type Updater struct {
	root       string
	repository string
	client     *http.Client
	keyring    openpgp.EntityList
	major      int

	run    sync.Mutex // held while an update runs
	mu     sync.Mutex
	status Status
}

// New returns an updater keeping its copies in root (created when needed).
func New(root string) (*Updater, error) {
	keyring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(jellyfinTeamKey))
	if err != nil {
		return nil, fmt.Errorf("jellyfin team key: %w", err)
	}
	u := &Updater{
		root:       root,
		repository: DefaultRepository,
		client:     &http.Client{Timeout: 10 * time.Minute},
		keyring:    keyring,
		major:      SupportedMajor,
	}
	u.status = Status{Installed: u.installed(), Major: u.major}
	return u, nil
}

// Dir is the folder of the version served, "" before the first install.
func (u *Updater) Dir() string {
	if u == nil {
		return ""
	}
	version := u.installed()
	if version == "" {
		return ""
	}
	return filepath.Join(u.root, version)
}

// Dirs is the folder of the version served followed by the previous one,
// if kept: a page loaded before an update still asks for the previous
// version's files (webpack chunks named by their hash). Nil before the
// first install.
func (u *Updater) Dirs() []string {
	current := u.Dir()
	if current == "" {
		return nil
	}
	dirs := []string{current}
	if previous := u.versions(filepath.Base(current)); len(previous) > 0 {
		dirs = append(dirs, filepath.Join(u.root, previous[0]))
	}
	return dirs
}

// Status reports the managed copy and the last check.
func (u *Updater) Status() Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.status
	s.Installed = u.installed()
	return s
}

// installed is the version "current" names, if its folder has a web client.
func (u *Updater) installed() string {
	raw, err := os.ReadFile(filepath.Join(u.root, "current"))
	if err != nil {
		return ""
	}
	version := strings.TrimSpace(string(raw))
	if _, ok := parseVersion(version); !ok {
		return ""
	}
	if st, err := os.Stat(filepath.Join(u.root, version, "index.html")); err != nil || st.IsDir() {
		return ""
	}
	return version
}

// versions lists the installed version folders other than except, newest
// first.
func (u *Updater) versions(except string) []string {
	entries, err := os.ReadDir(u.root)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if _, ok := parseVersion(e.Name()); ok && e.IsDir() && e.Name() != except {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return newer(mustParse(names[i]), mustParse(names[j])) })
	return names
}

// Run checks for a new release shortly after start and then daily, sooner
// again after a failed check, while enabled says so (it is read before
// every check: the setting changes without a restart).
func (u *Updater) Run(ctx context.Context, enabled func() bool) {
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		next := checkInterval
		if enabled() {
			if err := u.Update(ctx); err != nil {
				failures++
				next = retryDelay(failures)
				log.Printf("[jellyfin-web] update check failed (next try in %v): %v", next, err)
			} else {
				failures = 0
			}
		}
		timer.Reset(next)
	}
}

// retryDelay is the wait after the given number of failed checks in a row.
func retryDelay(failures int) time.Duration {
	delay := firstRetry
	for i := 1; i < failures && delay < checkInterval; i++ {
		delay *= 2
	}
	return min(delay, checkInterval)
}

// Update installs the newest release of the supported major version when it
// is not the one served yet, waiting for an update already running.
func (u *Updater) Update(ctx context.Context) error {
	u.run.Lock()
	u.setRunning()
	return u.runLocked(ctx)
}

// Start begins an update in the background, unless one is running; the
// status says Running from the moment it returns. The update stops after
// timeout.
func (u *Updater) Start(timeout time.Duration) {
	if !u.run.TryLock() {
		return
	}
	u.setRunning()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := u.runLocked(ctx); err != nil {
			log.Printf("[jellyfin-web] update failed: %v", err)
		}
	}()
}

func (u *Updater) setRunning() {
	u.mu.Lock()
	u.status.Running = true
	u.mu.Unlock()
}

// runLocked updates with u.run held and releases it.
func (u *Updater) runLocked(ctx context.Context) error {
	defer u.run.Unlock()
	latest, err := u.update(ctx)

	u.mu.Lock()
	defer u.mu.Unlock()
	u.status.Running = false
	u.status.CheckedAt = time.Now()
	if latest != "" {
		u.status.Latest = latest
	}
	u.status.Error = ""
	if err != nil {
		u.status.Error = err.Error()
	}
	return err
}

func (u *Updater) update(ctx context.Context) (string, error) {
	latest, err := u.latestRelease(ctx)
	if err != nil {
		return "", err
	}
	current := u.installed()
	if cur, ok := parseVersion(current); ok && !newer(mustParse(latest), cur) {
		return latest, nil
	}
	log.Printf("[jellyfin-web] installing %s (was %q)", latest, current)
	if err := u.install(ctx, latest); err != nil {
		return latest, fmt.Errorf("install %s: %w", latest, err)
	}
	log.Printf("[jellyfin-web] %s installed", latest)
	return latest, nil
}

var releaseFolder = regexp.MustCompile(`href="v(\d+(?:\.\d+){1,2})/"`)

// latestRelease is the newest release of the supported major version.
func (u *Updater) latestRelease(ctx context.Context) (string, error) {
	listing, err := u.getPage(ctx, u.repository)
	if err != nil {
		return "", err
	}
	var best []int
	latest := ""
	for _, m := range releaseFolder.FindAllStringSubmatch(string(listing), -1) {
		v, ok := parseVersion(m[1])
		if !ok || v[0] != u.major {
			continue
		}
		if best == nil || newer(v, best) {
			best, latest = v, m[1]
		}
	}
	if latest == "" {
		return "", fmt.Errorf("no jellyfin-web %d.x release listed", u.major)
	}
	return latest, nil
}

var webPackage = regexp.MustCompile(`href="(jellyfin-web_[^"/]+_all\.deb)"`)

// packageURL finds the release's jellyfin-web package (architecture "all":
// the amd64 folder has it like every other).
func (u *Updater) packageURL(ctx context.Context, version string) (string, error) {
	folder, err := url.JoinPath(u.repository, "v"+version, "amd64") // a path, not the version only
	if err != nil {
		return "", err
	}
	folder += "/"
	listing, err := u.getPage(ctx, folder)
	if err != nil {
		return "", err
	}
	var names []string
	for _, m := range webPackage.FindAllStringSubmatch(string(listing), -1) {
		name, err := url.PathUnescape(m[1])
		if err == nil && strings.HasPrefix(name, "jellyfin-web_"+version+"+") {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "", fmt.Errorf("no jellyfin-web package in %s", folder)
	}
	sort.Strings(names) // +deb12 before +deb13: the same web client in each
	return folder + url.PathEscape(names[0]), nil
}

func (u *Updater) install(ctx context.Context, version string) error {
	pkgURL, err := u.packageURL(ctx, version)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(u.root, 0o755); err != nil {
		return err
	}
	pkg, size, err := u.download(ctx, pkgURL)
	if err != nil {
		return err
	}
	defer func() {
		pkg.Close()
		os.Remove(pkg.Name())
	}()
	deb, err := readDeb(pkg, size)
	if err != nil {
		return err
	}
	if err := deb.verifySignature(u.keyring); err != nil {
		return err
	}
	control, err := deb.control()
	if err != nil {
		return err
	}
	// The signature proves Jellyfin built the package, not that it is the
	// release asked for: a mirror could hand out an older one.
	if control.Package != "jellyfin-web" || control.UpstreamVersion() != version {
		return fmt.Errorf("package is %s %s, not jellyfin-web %s", control.Package, control.Version, version)
	}
	staging, err := os.MkdirTemp(u.root, ".staging-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := deb.extractWeb(staging, control.Sums); err != nil {
		return err
	}
	if st, err := os.Stat(filepath.Join(staging, "index.html")); err != nil || st.IsDir() {
		return errors.New("package has no index.html")
	}
	target := filepath.Join(u.root, version)
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := os.Rename(staging, target); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(u.root, "current"), []byte(version+"\n")); err != nil {
		return err
	}
	u.prune(version)
	return nil
}

// prune keeps the version served and the newest other one (Dirs serves its
// files to pages loaded before the update; to go back to it by hand, turn
// automatic updates off and set Web Client Directory to its folder), and
// removes older versions and left-over staging folders and downloads.
func (u *Updater) prune(current string) {
	entries, err := os.ReadDir(u.root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, ".staging-") || strings.HasPrefix(name, ".download-") {
			_ = os.RemoveAll(filepath.Join(u.root, name))
		}
	}
	others := u.versions(current)
	for _, name := range others[min(1, len(others)):] {
		_ = os.RemoveAll(filepath.Join(u.root, name))
	}
}

// getPage fetches a repository listing.
func (u *Updater) getPage(ctx context.Context, target string) ([]byte, error) {
	resp, err := u.get(ctx, target)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := readAllLimited(resp.Body, 4<<20)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	return data, nil
}

// download saves a package into a temporary file below root, not memory.
func (u *Updater) download(ctx context.Context, target string) (*os.File, int64, error) {
	resp, err := u.get(ctx, target)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxPackageSize {
		return nil, 0, fmt.Errorf("%s: larger than %d bytes", target, maxPackageSize)
	}
	f, err := os.CreateTemp(u.root, ".download-")
	if err != nil {
		return nil, 0, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxPackageSize+1))
	if err == nil && n > maxPackageSize {
		err = fmt.Errorf("%s: larger than %d bytes", target, maxPackageSize)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, 0, err
	}
	return f, n, nil
}

func (u *Updater) get(ctx context.Context, target string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "mediastorm")
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: %s", target, resp.Status)
	}
	return resp, nil
}

// writeAtomic replaces name with data, complete on disk before the switch.
func writeAtomic(name string, data []byte) error {
	tmp := name + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// parseVersion reads "12.4" or "12.4.1".
func parseVersion(s string) ([]int, bool) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return nil, false
	}
	v := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || strconv.Itoa(n) != p {
			return nil, false
		}
		v[i] = n
	}
	return v, true
}

func mustParse(s string) []int {
	v, _ := parseVersion(s)
	if v == nil {
		return []int{-1, -1, -1}
	}
	return v
}

// newer tells whether version a is later than b.
func newer(a, b []int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
