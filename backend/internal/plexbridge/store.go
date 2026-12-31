package plexbridge

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// store keeps what Plex keeps on the server and mediastorm has no place for:
// chosen tracks, titles taken out of Continue Watching, ratings, and ordered
// lists. Keys are "profile|item".
type store struct {
	mu   sync.Mutex
	path string
	data storeData
}

type storeData struct {
	Tracks  map[string]choice  `json:"tracks"`
	Hidden  map[string]int64   `json:"hidden"` // last played (ms) when hidden
	Ratings map[string]float64 `json:"ratings"`
	Lists   []*userList        `json:"lists"`
}

// userList is a playlist or a collection.
type userList struct {
	ID         string      `json:"id"`
	Profile    string      `json:"profile"`
	Collection bool        `json:"collection,omitempty"`
	Section    string      `json:"section,omitempty"` // a collection's library (core ID)
	Title      string      `json:"title"`
	Summary    string      `json:"summary,omitempty"`
	Items      []listEntry `json:"items"`
	Next       int64       `json:"next"`
	Added      int64       `json:"added"`
	Updated    int64       `json:"updated"`
}

type listEntry struct {
	N    int64  `json:"n"`
	Item string `json:"item"`
}

func newStore(path string) *store {
	st := &store{path: path}
	if path != "" {
		if raw, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(raw, &st.data); err != nil {
				setAside(path, err)
				st.data = storeData{}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			setAside(path, err)
		}
	}
	d := &st.data
	if d.Tracks == nil {
		d.Tracks = map[string]choice{}
	}
	if d.Hidden == nil {
		d.Hidden = map[string]int64{}
	}
	if d.Ratings == nil {
		d.Ratings = map[string]float64{}
	}
	return st
}

// change alters the data and saves it.
func (st *store) change(fn func(d *storeData)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	fn(&st.data)
	st.saveLocked()
}

func (st *store) saveLocked() {
	if st.path == "" {
		return
	}
	raw, err := json.Marshal(st.data)
	if err == nil {
		err = writeSecret(st.path, raw)
	}
	if err != nil {
		log.Printf("[plex-bridge] choices not saved: %v", err)
	}
}

func (st *store) tracks(profile, part string) choice {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.data.Tracks[profile+"|"+part]
}

func (st *store) rating(profile, item string) float64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.data.Ratings[profile+"|"+item]
}

func (st *store) rate(profile, item string, v float64) {
	st.change(func(d *storeData) {
		if v < 0 {
			delete(d.Ratings, profile+"|"+item)
		} else {
			d.Ratings[profile+"|"+item] = v
		}
	})
}

func lastPlayed(it dto.BaseItemDto) int64 {
	if it.UserData == nil || it.UserData.LastPlayedDate == nil {
		return 0
	}
	return it.UserData.LastPlayedDate.UnixMilli()
}

// hide takes a title out of Continue Watching until it is played again.
func (st *store) hide(profile string, it dto.BaseItemDto) {
	st.change(func(d *storeData) { d.Hidden[profile+"|"+it.ID] = lastPlayed(it) })
}

func (st *store) hidden(profile string, it dto.BaseItemDto) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	at, ok := st.data.Hidden[profile+"|"+it.ID]
	return ok && lastPlayed(it) <= at
}

// lists copies a profile's playlists or collections.
func (st *store) lists(profile string, collections bool) []userList {
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []userList
	for _, l := range st.data.Lists {
		if l.Profile == profile && l.Collection == collections {
			out = append(out, l.copy())
		}
	}
	return out
}

func (l *userList) copy() userList {
	c := *l
	c.Items = slices.Clone(l.Items)
	return c
}

func (l *userList) add(items ...string) {
	for _, it := range items {
		if l.Collection && slices.ContainsFunc(l.Items, func(e listEntry) bool { return e.Item == it }) {
			continue
		}
		l.Next++
		l.Items = append(l.Items, listEntry{l.Next, it})
	}
}

// move puts an entry behind another one, or first (after 0).
func move(items []listEntry, n, after int64) []listEntry {
	from := slices.IndexFunc(items, func(e listEntry) bool { return e.N == n })
	if from < 0 {
		return items
	}
	e := items[from]
	items = slices.Delete(slices.Clone(items), from, from+1)
	to := 0
	if after != 0 {
		to = slices.IndexFunc(items, func(e listEntry) bool { return e.N == after }) + 1
	}
	return slices.Insert(items, to, e)
}

func (st *store) createList(l userList, items []string) userList {
	l.ID, l.Added = randomHex(8), time.Now().Unix()
	l.Updated = l.Added
	l.add(items...)
	st.change(func(d *storeData) { c := l.copy(); d.Lists = append(d.Lists, &c) })
	return l
}

// list finds a list by its ID; fn, if given, changes it.
func (st *store) list(profile, id string, fn func(*userList)) (userList, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	i := slices.IndexFunc(st.data.Lists, func(l *userList) bool { return l.ID == id && l.Profile == profile })
	if i < 0 {
		return userList{}, false
	}
	l := st.data.Lists[i]
	if fn != nil {
		fn(l)
		l.Updated = time.Now().Unix()
		st.saveLocked()
	}
	return l.copy(), true
}

func (st *store) deleteList(profile, id string) {
	st.change(func(d *storeData) {
		d.Lists = slices.DeleteFunc(d.Lists, func(l *userList) bool { return l.ID == id && l.Profile == profile })
	})
}

// choice holds the tracks picked for a version, by stream index. Apps set them
// with a PUT on the part and only then ask for a decision.
// What they were is kept too: a title may be played from another release the
// next time.
type choice struct {
	Audio    *int   `json:"audio,omitempty"`
	Sound    *track `json:"sound,omitempty"`
	Subtitle *int   `json:"subtitle,omitempty"` // -1: none
	Text     *track `json:"text,omitempty"`
}

// track tells a release's tracks apart.
type track struct {
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
	Codec    string `json:"codec,omitempty"`
	Forced   bool   `json:"forced,omitempty"`
}

func trackAt(streams []dto.MediaStream, kind string, index int) *track {
	for _, st := range streams {
		if st.Type == kind && st.Index == index {
			return &track{st.Language, st.Title, st.Codec, st.IsForced}
		}
	}
	return nil
}

// on finds the chosen tracks among a release's streams: the same or else the
// most similar one of the language, or none (nil).
func (v choice) on(streams []dto.MediaStream) (audio, subtitle *int) {
	comments := func(title string) bool { return strings.Contains(strings.ToLower(title), "comment") }
	find := func(kind string, index int, was *track) *int {
		best, found := 0, (*int)(nil)
		for _, st := range streams {
			if st.Type != kind {
				continue
			}
			score := 1
			if st.Index == index {
				score++
			}
			if was != nil {
				if !strings.EqualFold(st.Language, was.Language) || st.IsForced != was.Forced {
					continue
				}
				if st.Codec == was.Codec {
					score += 2
				}
				if st.Title == was.Title {
					score += 4
				}
				if comments(st.Title) == comments(was.Title) {
					score += 8
				}
			} else if st.Index != index {
				continue
			}
			if score > best {
				n := st.Index
				best, found = score, &n
			}
		}
		return found
	}
	if v.Audio != nil {
		audio = find("Audio", *v.Audio, v.Sound)
	}
	if v.Subtitle != nil && *v.Subtitle < 0 {
		none := -1
		subtitle = &none
	} else if v.Subtitle != nil {
		subtitle = find("Subtitle", *v.Subtitle, v.Text)
	}
	return audio, subtitle
}

func sameIndex(a, b *int) bool { return a == b || a != nil && b != nil && *a == *b }

// apply puts a choice into a version as its default tracks.
func (v choice) apply(src *dto.MediaSourceInfo) {
	audio, subtitle := v.on(src.MediaStreams)
	if audio != nil {
		src.DefaultAudioStreamIndex = audio
	}
	if subtitle != nil {
		src.DefaultSubtitleStreamIndex = subtitle
	}
}

// splitPart takes a version's key apart: the item, and the version's name
// ("" for the first one).
func splitPart(key string) (guid, name string, ok bool) {
	guid, rest, ok := strings.Cut(key, "#v")
	if !ok || strings.Contains(rest, "#s") {
		return "", "", false
	}
	return guid, strings.TrimPrefix(rest, ":"), true
}

// splitStream takes a stream's key apart: its version's key and its index.
func splitStream(key string) (part string, index int, ok bool) {
	i := strings.LastIndex(key, "#s")
	if i < 0 {
		return "", 0, false
	}
	index, err := strconv.Atoi(key[i+2:])
	return key[:i], index, err == nil
}
