// Package trash reads TRaSH-Guides JSON (custom formats, custom format
// groups, quality profiles, quality sizes and conflicts) into a Snapshot.
//
// TRaSH-Guides content is MIT licensed (Copyright (c) TRaSH). A snapshot of
// the JSON is bundled with mediastorm for offline use; see bundle.go.
package trash

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"novastream/internal/arr"
)

// ProfileItem is a quality or quality group in a TRaSH profile. Items are
// ordered from most to least preferred, as shown in the *arr UI.
type ProfileItem struct {
	Name    string   `json:"name"`
	Allowed FlexBool `json:"allowed"`
	Items   []string `json:"items,omitempty"`
}

// QualityProfile is a TRaSH quality profile.
type QualityProfile struct {
	TrashID               string            `json:"trash_id"`
	Name                  string            `json:"name"`
	TrashDescription      string            `json:"trash_description,omitempty"`
	TrashURL              string            `json:"trash_url,omitempty"`
	Group                 int               `json:"group,omitempty"`
	TrashScoreSet         string            `json:"trash_score_set,omitempty"`
	UpgradeAllowed        FlexBool          `json:"upgradeAllowed"`
	Cutoff                string            `json:"cutoff"`
	MinFormatScore        int               `json:"minFormatScore"`
	CutoffFormatScore     int               `json:"cutoffFormatScore"`
	MinUpgradeFormatScore int               `json:"minUpgradeFormatScore"`
	Language              string            `json:"language,omitempty"`
	Items                 []ProfileItem     `json:"items"`
	FormatItems           map[string]string `json:"formatItems"`
}

// GroupFormat is one custom format reference inside a CF group.
type GroupFormat struct {
	Name     string    `json:"name"`
	TrashID  string    `json:"trash_id"`
	Required FlexBool  `json:"required"`
	Default  *FlexBool `json:"default,omitempty"`
}

// CFGroup is an optional bundle of custom formats a profile may enable.
type CFGroup struct {
	TrashID          string        `json:"trash_id"`
	Name             string        `json:"name"`
	TrashDescription string        `json:"trash_description,omitempty"`
	Default          FlexBool      `json:"default,omitempty"`
	CustomFormats    []GroupFormat `json:"custom_formats"`
	QualityProfiles  struct {
		Include map[string]string `json:"include,omitempty"`
		Exclude map[string]string `json:"exclude,omitempty"`
	} `json:"quality_profiles"`
}

// AppliesTo reports whether the group is offered for a profile.
func (g CFGroup) AppliesTo(profileTrashID string) bool {
	for _, id := range g.QualityProfiles.Exclude {
		if id == profileTrashID {
			return false
		}
	}
	if len(g.QualityProfiles.Include) == 0 {
		return true
	}
	for _, id := range g.QualityProfiles.Include {
		if id == profileTrashID {
			return true
		}
	}
	return false
}

// FlexBool decodes JSON booleans that TRaSH occasionally writes as strings.
type FlexBool bool

// UnmarshalJSON accepts true/false and "true"/"false".
func (b *FlexBool) UnmarshalJSON(data []byte) error {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(string(data)), "\"")) {
	case "true", "1", "yes":
		*b = true
	case "false", "0", "no", "", "null":
		*b = false
	default:
		return fmt.Errorf("invalid boolean %s", data)
	}
	return nil
}

// QualitySize is one quality-size definition file.
type QualitySize struct {
	TrashID   string `json:"trash_id"`
	Type      string `json:"type"`
	Qualities []struct {
		Quality   string   `json:"quality"`
		Min       float64  `json:"min"`
		Preferred *float64 `json:"preferred"`
		Max       *float64 `json:"max"`
	} `json:"qualities"`
}

// ProfileGroup is a UI grouping of profiles (Standard, German, ...).
type ProfileGroup struct {
	Name     string            `json:"name"`
	Profiles map[string]string `json:"profiles"`
}

// Conflict is a set of custom formats that should not be enabled together.
type Conflict struct {
	Formats map[string]string `json:"formats"` // trash_id -> name
}

// AppData holds one app's TRaSH content.
type AppData struct {
	CustomFormats map[string]arr.CustomFormat `json:"customFormats"`
	Groups        map[string]CFGroup          `json:"groups"`
	Profiles      map[string]QualityProfile   `json:"profiles"`
	QualitySizes  map[string]QualitySize      `json:"qualitySizes"`
	ProfileGroups []ProfileGroup              `json:"profileGroups,omitempty"`
	Conflicts     []Conflict                  `json:"conflicts,omitempty"`
	// FormatSources maps each custom format to the source it was taken
	// from and Shadowed lists the lower-precedence sources that define the
	// same trash_id too. Merge sets both.
	FormatSources map[string]string   `json:"formatSources,omitempty"`
	Shadowed      map[string][]string `json:"shadowed,omitempty"`
}

// Snapshot is a parsed copy of the TRaSH-Guides JSON at one commit.
type Snapshot struct {
	Commit string               `json:"commit"`
	Source string               `json:"source,omitempty"`
	Apps   map[arr.App]*AppData `json:"apps"`
	// Parts lists the merged sources, highest precedence first.
	Parts []string `json:"parts,omitempty"`
	// Skipped lists files that could not be read ("path: error"); the rest
	// of the snapshot is usable without them.
	Skipped []string `json:"skipped,omitempty"`
}

// FormatSource returns the source a custom format came from and the
// lower-precedence sources that also define it.
func (s *Snapshot) FormatSource(app arr.App, key string) (string, []string) {
	data := s.App(app)
	if src, ok := data.FormatSources[key]; ok {
		return src, data.Shadowed[key]
	}
	return s.Source, nil
}

// SourceNames lists the sources a snapshot is made of, highest precedence
// first.
func (s *Snapshot) SourceNames() []string {
	if len(s.Parts) > 0 {
		return append([]string(nil), s.Parts...)
	}
	if s.Source != "" {
		return []string{s.Source}
	}
	return nil
}

// App returns the data for one app (never nil).
func (s *Snapshot) App(app arr.App) *AppData {
	if s == nil || s.Apps == nil || s.Apps[app] == nil {
		return &AppData{}
	}
	return s.Apps[app]
}

// CustomFormats returns every custom format of an app sorted by name.
func (s *Snapshot) CustomFormats(app arr.App) []arr.CustomFormat {
	data := s.App(app)
	out := make([]arr.CustomFormat, 0, len(data.CustomFormats))
	for _, cf := range data.CustomFormats {
		out = append(out, cf)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ProfileList returns an app's profiles sorted by group then name.
func (s *Snapshot) ProfileList(app arr.App) []QualityProfile {
	data := s.App(app)
	out := make([]QualityProfile, 0, len(data.Profiles))
	for _, p := range data.Profiles {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Group != out[j].Group {
			return out[i].Group < out[j].Group
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// GroupsFor returns the CF groups offered for a profile, sorted by name.
func (s *Snapshot) GroupsFor(app arr.App, profileTrashID string) []CFGroup {
	data := s.App(app)
	var out []CFGroup
	for _, g := range data.Groups {
		if g.AppliesTo(profileTrashID) {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ScoreFor returns a format's score in a score set, falling back to the
// "default" set and then 0, as TRaSH documents.
func ScoreFor(cf arr.CustomFormat, scoreSet string) int {
	if scoreSet != "" {
		if v, ok := cf.TrashScores[scoreSet]; ok {
			return v
		}
	}
	return cf.TrashScores["default"]
}

// ConflictsFor returns, for an enabled format set, every pair of enabled
// formats that TRaSH marks as conflicting.
func (s *Snapshot) ConflictsFor(app arr.App, enabled map[string]bool) [][]string {
	var out [][]string
	for _, c := range s.App(app).Conflicts {
		var hit []string
		for id, name := range c.Formats {
			if enabled[id] {
				hit = append(hit, name)
			}
		}
		if len(hit) > 1 {
			sort.Strings(hit)
			out = append(out, hit)
		}
	}
	return out
}

// fileSystem abstracts the docs/json tree.
type fileSystem interface {
	ReadDir(name string) ([]fs.DirEntry, error)
	ReadFile(name string) ([]byte, error)
}

type osFS struct{ root string }

func (o osFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return os.ReadDir(filepath.Join(o.root, filepath.FromSlash(name)))
}
func (o osFS) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(o.root, filepath.FromSlash(name)))
}

type mapFS map[string][]byte

func (m mapFS) ReadDir(name string) ([]fs.DirEntry, error) {
	prefix := strings.TrimSuffix(name, "/") + "/"
	seen := map[string]bool{}
	var out []fs.DirEntry
	for p := range m {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := strings.TrimPrefix(p, prefix)
		if strings.Contains(rest, "/") || seen[rest] {
			continue
		}
		seen[rest] = true
		out = append(out, fileEntry(rest))
	}
	if len(out) == 0 {
		return nil, fs.ErrNotExist
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

func (m mapFS) ReadFile(name string) ([]byte, error) {
	if data, ok := m[name]; ok {
		return data, nil
	}
	return nil, fs.ErrNotExist
}

type fileEntry string

func (f fileEntry) Name() string               { return string(f) }
func (f fileEntry) IsDir() bool                { return false }
func (f fileEntry) Type() fs.FileMode          { return 0 }
func (f fileEntry) Info() (fs.FileInfo, error) { return nil, fs.ErrNotExist }

// LoadDir reads a checked-out docs/json directory. A file named COMMIT in the
// directory, when present, provides the snapshot's commit.
func LoadDir(dir string) (*Snapshot, error) {
	snap, err := load(osFS{root: dir})
	if err != nil {
		return nil, err
	}
	if data, err := os.ReadFile(filepath.Join(dir, "COMMIT")); err == nil {
		snap.Commit = strings.TrimSpace(string(data))
	}
	snap.Source = dir
	return snap, nil
}

// MaxArchiveBytes bounds the uncompressed size accepted from an archive.
const MaxArchiveBytes = 64 << 20

// LoadArchive reads a GitHub tar.gz of the Guides repository (or a bundle
// produced by BuildBundle), keeping only docs/json content.
func LoadArchive(r io.Reader, commit string) (*Snapshot, error) {
	files, err := readArchive(r)
	if err != nil {
		return nil, err
	}
	if c, ok := files["COMMIT"]; ok && commit == "" {
		commit = strings.TrimSpace(string(c))
	}
	snap, err := load(files)
	if err != nil {
		return nil, err
	}
	snap.Commit = commit
	return snap, nil
}

// CompactArchive turns a Guides archive into the compact bundle format
// (docs/json only, JSON compacted): what is worth caching of a 25 MB
// repository download is about 120 KB.
func CompactArchive(archive []byte, commit string) ([]byte, error) {
	files, err := readArchive(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	delete(files, "COMMIT")
	var out bytes.Buffer
	if err := writeBundle(files, commit, &out); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// readArchive collects the docs/json files of an archive.
func readArchive(r io.Reader) (mapFS, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("trash archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := mapFS{}
	total := int64(0)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("trash archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := path.Clean(strings.ReplaceAll(hdr.Name, "\\", "/"))
		idx := strings.Index(name, "docs/json/")
		var rel string
		switch {
		case idx >= 0:
			rel = name[idx+len("docs/json/"):]
		case strings.HasPrefix(name, "json/"):
			rel = strings.TrimPrefix(name, "json/")
		default:
			continue
		}
		if !strings.HasSuffix(rel, ".json") && rel != "COMMIT" {
			continue
		}
		total += hdr.Size
		if total > MaxArchiveBytes {
			return nil, fmt.Errorf("trash archive: docs/json exceeds %d bytes", MaxArchiveBytes)
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil {
			return nil, fmt.Errorf("trash archive %s: %w", name, err)
		}
		files[rel] = data
	}
	return files, nil
}

func readJSON(fsys fileSystem, name string, target any) error {
	data, err := fsys.ReadFile(name)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func listJSON(fsys fileSystem, dir string) []string {
	entries, err := fsys.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			out = append(out, dir+"/"+e.Name())
		}
	}
	sort.Strings(out)
	return out
}
