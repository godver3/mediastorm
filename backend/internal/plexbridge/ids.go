package plexbridge

import (
	"encoding/json"
	"errors"
	"hash/fnv"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Plex apps expect numbers where the core has GUIDs. A number is derived from
// the GUID, so it is the same again even if the table is lost; the table maps
// it back and settles the rare clash.
type idTable struct {
	mu    sync.RWMutex
	byNum map[int64]string
	byKey map[string]int64
	short map[int64]bool // not stored
	path  string
	dirty bool
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

// maxShort bounds the numbers that are not stored.
const maxShort = 200_000

func newIDTable(path string) *idTable {
	t := &idTable{byNum: map[int64]string{}, byKey: map[string]int64{}, short: map[int64]bool{}, path: path, stop: make(chan struct{}), done: make(chan struct{})}
	if err := t.load(); err != nil {
		log.Printf("[plex-bridge] id table not read (%v); starting empty", err)
	}
	go t.flushLoop()
	return t
}

// num returns the number of a key: a GUID, or a GUID with a suffix for things
// below an item (versions, streams).
func (t *idTable) num(key string) int64 { return t.assign(key, true) }

// brief is num for things that are soon gone (guide entries, live sessions).
// Their numbers are only known until the next start.
func (t *idTable) brief(key string) int64 { return t.assign(key, false) }

func (t *idTable) assign(key string, keep bool) int64 {
	if key == "" {
		return 0
	}
	t.mu.RLock()
	n, ok := t.byKey[key]
	passing := t.short[n]
	t.mu.RUnlock()
	if ok && !(keep && passing) {
		return n
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	n = int64(h.Sum64() & 0x7fffffff)
	t.mu.Lock()
	defer t.mu.Unlock()
	if known, ok := t.byKey[key]; ok {
		if keep && t.short[known] { // it is to last after all
			delete(t.short, known)
			t.dirty = true
		}
		return known
	}
	for {
		if n == 0 {
			n = 1
		}
		if _, taken := t.byNum[n]; !taken {
			break
		}
		n = (n + 1) & 0x7fffffff
	}
	t.byNum[n], t.byKey[key] = key, n
	if keep {
		t.dirty = true
	} else {
		// A guide brings new programmes every day. A number that is
		// forgotten and needed again is the same as before.
		if len(t.short) >= maxShort {
			for old := range t.short {
				delete(t.byKey, t.byNum[old])
				delete(t.byNum, old)
			}
			clear(t.short)
			t.byNum[n], t.byKey[key] = key, n
		}
		t.short[n] = true
	}
	return n
}

func (t *idTable) key(n int64) (string, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	k, ok := t.byNum[n]
	return k, ok
}

func (t *idTable) load() error {
	if t.path == "" {
		return nil
	}
	data, err := os.ReadFile(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var m map[int64]string
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	for n, k := range m {
		t.byNum[n], t.byKey[k] = k, n
	}
	return nil
}

func (t *idTable) flush() error {
	t.mu.Lock()
	if !t.dirty || t.path == "" {
		t.mu.Unlock()
		return nil
	}
	all := make(map[int64]string, len(t.byNum))
	for n, key := range t.byNum {
		if !t.short[n] {
			all[n] = key
		}
	}
	data, err := json.Marshal(all)
	t.dirty = false
	t.mu.Unlock()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(t.path), 0o755)
	}
	if err == nil {
		tmp := t.path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, t.path)
		}
	}
	if err != nil {
		t.mu.Lock()
		t.dirty = true
		t.mu.Unlock()
	}
	return err
}

func (t *idTable) flushLoop() {
	defer close(t.done)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-t.stop:
			if err := t.flush(); err != nil {
				log.Printf("[plex-bridge] id table not written: %v", err)
			}
			return
		}
		if err := t.flush(); err != nil {
			log.Printf("[plex-bridge] id table not written: %v", err)
		}
	}
}

func (t *idTable) close() {
	t.once.Do(func() { close(t.stop) })
	<-t.done
}
