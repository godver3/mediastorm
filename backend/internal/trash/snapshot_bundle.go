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

func load(fsys fileSystem) (*Snapshot, error) {
	snap := &Snapshot{Apps: map[arr.App]*AppData{}}
	for _, app := range []arr.App{arr.AppSonarr, arr.AppRadarr} {
		base := string(app)
		data := &AppData{
			CustomFormats: map[string]arr.CustomFormat{},
			Groups:        map[string]CFGroup{},
			Profiles:      map[string]QualityProfile{},
			QualitySizes:  map[string]QualitySize{},
		}
		// A malformed file is skipped and reported in Snapshot.Skipped
		// rather than failing the whole snapshot: one broken format in a
		// fork must not take every preset down. A profile that references a
		// skipped format reports it in Built.Missing.
		skip := func(p string, err error) {
			snap.Skipped = append(snap.Skipped, fmt.Sprintf("%s: %v", p, err))
		}
		for _, p := range listJSON(fsys, base+"/cf") {
			var cf arr.CustomFormat
			if err := readJSON(fsys, p, &cf); err != nil {
				skip(p, err)
				continue
			}
			if cf.TrashID == "" {
				skip(p, errors.New("custom format without trash_id"))
				continue
			}
			data.CustomFormats[cf.TrashID] = cf
		}
		for _, p := range listJSON(fsys, base+"/cf-groups") {
			var g CFGroup
			if err := readJSON(fsys, p, &g); err != nil {
				skip(p, err)
				continue
			}
			if g.TrashID == "" {
				skip(p, errors.New("custom format group without trash_id"))
				continue
			}
			data.Groups[g.TrashID] = g
		}
		for _, p := range listJSON(fsys, base+"/quality-profiles") {
			var qp QualityProfile
			if err := readJSON(fsys, p, &qp); err != nil {
				skip(p, err)
				continue
			}
			if qp.TrashID == "" {
				skip(p, errors.New("quality profile without trash_id"))
				continue
			}
			data.Profiles[qp.TrashID] = qp
		}
		for _, p := range listJSON(fsys, base+"/quality-size") {
			var qs QualitySize
			if err := readJSON(fsys, p, &qs); err != nil {
				skip(p, err)
				continue
			}
			if qs.Type == "" {
				qs.Type = strings.TrimSuffix(path.Base(p), ".json")
			}
			data.QualitySizes[qs.Type] = qs
		}
		for _, p := range listJSON(fsys, base+"/quality-profile-groups") {
			var groups []ProfileGroup
			if err := readJSON(fsys, p, &groups); err == nil {
				data.ProfileGroups = append(data.ProfileGroups, groups...)
			}
		}
		var conflicts struct {
			CustomFormats []map[string]struct {
				Name string `json:"name"`
			} `json:"custom_formats"`
		}
		if err := readJSON(fsys, base+"/conflicts.json", &conflicts); err == nil {
			for _, set := range conflicts.CustomFormats {
				c := Conflict{Formats: map[string]string{}}
				for id, v := range set {
					c.Formats[id] = v.Name
				}
				data.Conflicts = append(data.Conflicts, c)
			}
		}
		if len(data.CustomFormats) > 0 || len(data.Profiles) > 0 {
			snap.Apps[app] = data
		}
	}
	if len(snap.Apps) == 0 {
		return nil, errors.New("trash: no sonarr or radarr content found (expected docs/json/{sonarr,radarr}/cf)")
	}
	return snap, nil
}

// BuildBundle writes the docs/json content of a snapshot directory as a
// compact tar.gz (used to refresh the embedded bundle).
func BuildBundle(dir, commit string, w io.Writer) error {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".json") {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		top := strings.SplitN(rel, "/", 2)[0]
		if top != "sonarr" && top != "radarr" {
			return nil
		}
		paths = append(paths, rel)
		return nil
	})
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	for _, rel := range paths {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		files[rel] = data
	}
	return writeBundle(files, commit, w)
}

// writeBundle writes the sonarr/ and radarr/ JSON files, compacted and in
// a stable order, plus the commit.
func writeBundle(files map[string][]byte, commit string, w io.Writer) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	var paths []string
	for rel := range files {
		if top := strings.SplitN(rel, "/", 2)[0]; top == "sonarr" || top == "radarr" {
			paths = append(paths, rel)
		}
	}
	sort.Strings(paths)
	write := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: "json/" + name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	for _, rel := range paths {
		// Malformed JSON is kept as is: load skips it and reports it in
		// Snapshot.Skipped instead of the whole archive failing here.
		data := files[rel]
		var compact bytes.Buffer
		if err := json.Compact(&compact, data); err == nil {
			data = compact.Bytes()
		}
		if err := write(rel, data); err != nil {
			return err
		}
	}
	if err := write("COMMIT", []byte(commit+"\n")); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func sameFormat(a, b arr.CustomFormat) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

func sourceName(s *Snapshot) string {
	if s.Source == "" {
		return "source"
	}
	return s.Source
}

// hasConflict reports whether list has a conflict set with c's formats.
func hasConflict(list []Conflict, c Conflict) bool {
	key := func(c Conflict) string {
		ids := make([]string, 0, len(c.Formats))
		for id := range c.Formats {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return strings.Join(ids, ",")
	}
	want := key(c)
	for _, x := range list {
		if key(x) == want {
			return true
		}
	}
	return false
}

// Merge combines snapshots; earlier snapshots take precedence when two
// contain the same trash_id. The merged commit lists every part as
// "source@commit".
func Merge(snaps ...*Snapshot) *Snapshot {
	out := &Snapshot{Apps: map[arr.App]*AppData{}}
	var commits []string
	for i := len(snaps) - 1; i >= 0; i-- {
		s := snaps[i]
		if s == nil {
			continue
		}
		name := sourceName(s)
		for app, data := range s.Apps {
			dst := out.Apps[app]
			if dst == nil {
				dst = &AppData{CustomFormats: map[string]arr.CustomFormat{}, Groups: map[string]CFGroup{}, Profiles: map[string]QualityProfile{}, QualitySizes: map[string]QualitySize{},
					FormatSources: map[string]string{}, Shadowed: map[string][]string{}}
				out.Apps[app] = dst
			}
			for k, v := range data.CustomFormats {
				// Sources are applied from lowest to highest precedence, so
				// the previous owner is the next one down. Identical copies
				// (a fork that did not change a format) are not worth noting.
				if prev, ok := dst.FormatSources[k]; ok && prev != name && !sameFormat(dst.CustomFormats[k], v) {
					dst.Shadowed[k] = append([]string{prev}, dst.Shadowed[k]...)
				}
				dst.CustomFormats[k] = v
				dst.FormatSources[k] = name
			}
			for k, v := range data.Groups {
				dst.Groups[k] = v
			}
			for k, v := range data.Profiles {
				dst.Profiles[k] = v
			}
			for k, v := range data.QualitySizes {
				dst.QualitySizes[k] = v
			}
			// A fork usually repeats upstream's profile groups and conflict
			// sets: a group of the same name is replaced, a conflict set with
			// the same formats kept once.
		groups:
			for _, g := range data.ProfileGroups {
				for i := range dst.ProfileGroups {
					if dst.ProfileGroups[i].Name == g.Name {
						dst.ProfileGroups[i] = g
						continue groups
					}
				}
				dst.ProfileGroups = append(dst.ProfileGroups, g)
			}
			for _, c := range data.Conflicts {
				if !hasConflict(dst.Conflicts, c) {
					dst.Conflicts = append(dst.Conflicts, c)
				}
			}
		}
	}
	for _, s := range snaps {
		if s == nil {
			continue
		}
		name := sourceName(s)
		commits = append(commits, name+"@"+s.Commit)
		out.Parts = append(out.Parts, name)
		for _, sk := range s.Skipped {
			if len(snaps) > 1 {
				sk = name + ": " + sk
			}
			out.Skipped = append(out.Skipped, sk)
		}
	}
	if len(commits) == 1 && snaps[0] != nil {
		out.Commit = snaps[0].Commit
		out.Source = snaps[0].Source
	} else {
		out.Commit = strings.Join(commits, ",")
		out.Source = "merged"
	}
	return out
}
