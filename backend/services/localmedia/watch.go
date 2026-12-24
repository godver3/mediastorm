package localmedia

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"novastream/models"
)

// Watching a library scans it soon after files in it changed. It does not
// replace scheduled scans: changes on network drives made by other machines go
// unnoticed, and so does a drive mounted below a root folder later on.

var (
	// A scan waits until nothing has changed for this long: a file being
	// copied is written to all the time.
	watchQuietPeriod = 10 * time.Second
	// Where files keep coming, it runs this long after the first one.
	watchMaxDelay = 2 * time.Minute
	// That a file goes on growing is no reason to scan more often than this.
	watchGrowthInterval = time.Minute
	// After a scan that failed, the next ones wait longer and longer, up to this.
	watchMaxRetry = time.Hour
	// A root folder that is gone or was replaced (a drive mounted late) is
	// looked for this often.
	watchRootInterval = time.Minute
)

type watchedLibrary struct {
	roots  []string
	cancel context.CancelFunc
}

// WatchLibraries watches the folders of these libraries, and no others, until
// ctx ends. Calling it again with the same libraries changes nothing.
func (s *Service) WatchLibraries(ctx context.Context, libraries []models.LocalMediaLibrary) {
	// Elsewhere watching a folder can take an open file for each file in it.
	if runtime.GOOS != "linux" {
		return
	}
	wanted := make(map[string]models.LocalMediaLibrary, len(libraries))
	for _, library := range libraries {
		wanted[library.ID] = library
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for id, watched := range s.watched {
		if library, ok := wanted[id]; !ok || !slices.Equal(watched.roots, libraryRoots(library)) {
			watched.cancel()
			delete(s.watched, id)
		}
	}
	for id, library := range wanted {
		if _, ok := s.watched[id]; ok || ctx.Err() != nil {
			continue
		}
		if s.watched == nil {
			s.watched = make(map[string]watchedLibrary)
		}
		watchCtx, cancel := context.WithCancel(ctx)
		s.watched[id] = watchedLibrary{roots: slices.Clone(libraryRoots(library)), cancel: cancel}
		s.watchers.Go(func() { s.watchLibrary(watchCtx, library) })
	}
}

// scanTimer tells when to scan after changes.
type scanTimer struct {
	*time.Timer
	firstChange time.Time // since the last scan, zero when files only grew
	// No scan starts before these times: they leave a slow scan's library
	// alone for a while, and longer when files only grew.
	earliest, earliestGrown time.Time
}

func newScanTimer() *scanTimer {
	t := &scanTimer{Timer: time.NewTimer(time.Hour)}
	t.Stop()
	return t
}

func (t *scanTimer) changed(change folderChange) {
	if change == noChange {
		return
	}
	now := time.Now()
	if change == filesChanged && t.firstChange.IsZero() {
		t.firstChange = now
	}
	at := now.Add(watchQuietPeriod)
	if limit := t.firstChange.Add(watchMaxDelay); !t.firstChange.IsZero() && limit.Before(at) {
		at = limit
	}
	t.Reset(max(at.Sub(now), t.tooEarly()))
}

// tooEarly is how long a scan has to wait yet for the last one's sake.
func (t *scanTimer) tooEarly() time.Duration {
	if t.firstChange.IsZero() {
		return max(0, time.Until(t.earliestGrown))
	}
	return max(0, time.Until(t.earliest))
}

// scanned starts the pause after a scan.
func (t *scanTimer) scanned(took time.Duration) {
	pause := min(10*took, 15*time.Minute)
	t.earliest = time.Now().Add(pause)
	t.earliestGrown = time.Now().Add(max(pause, watchGrowthInterval))
}

// retry scans again after a pause, for changes since firstChange, or sooner
// when something changes until then.
func (t *scanTimer) retry(firstChange time.Time, pause time.Duration) {
	if !firstChange.IsZero() {
		t.firstChange = firstChange
	}
	t.earliest = time.Now().Add(min(pause, watchMaxDelay))
	t.earliestGrown = t.earliest
	t.Reset(pause)
}

// retryPause is how long to wait after so many failed scans in a row.
func retryPause(failures int) time.Duration {
	return min(watchMaxDelay<<min(failures-1, 10), watchMaxRetry)
}

func (s *Service) watchLibrary(ctx context.Context, library models.LocalMediaLibrary) {
	watcher, err := fsnotify.NewWatcher()
	for logged := false; err != nil; watcher, err = fsnotify.NewWatcher() {
		if !logged {
			logged = true
			log.Printf("[localmedia] cannot watch library=%q id=%s yet, only scheduled scans find new files: %v", library.Name, library.ID, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(watchRootInterval):
		}
	}
	defer watcher.Close()
	folders := newWatchedFolders(watcher, libraryRoots(library))
	log.Printf("[localmedia] watching library=%q id=%s folders=%d", library.Name, library.ID, len(folders.folders))

	// The errors are read apart from the loop: the watcher may wait for one to be
	// read while it holds the lock that adding a folder needs.
	overflowed := make(chan struct{}, 1)
	go func() {
		for err := range watcher.Errors {
			log.Printf("[localmedia] watching library=%q id=%s: %v", library.Name, library.ID, err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				select {
				case overflowed <- struct{}{}:
				default:
				}
			}
		}
	}()

	timer := newScanTimer()
	defer timer.Stop()
	rootTicker := time.NewTicker(watchRootInterval)
	defer rootTicker.Stop()
	type scanResult struct {
		firstChange time.Time
		emptied     map[string]os.FileInfo
		took        time.Duration
		err         error
	}
	scanned := make(chan scanResult, 1)
	scanning, again, failures := false, false, 0
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			timer.changed(folders.handle(event))
		case <-overflowed:
			// Folders may have come and gone unseen.
			for root := range folders.roots {
				folders.remove(root)
			}
			for root := range folders.roots {
				folders.add(root)
			}
			timer.changed(filesChanged)
		case <-rootTicker.C:
			for root := range folders.roots {
				timer.changed(folders.checkRoot(root))
			}
		case <-timer.C:
			if scanning {
				again = true
				continue
			}
			if wait := timer.tooEarly(); wait > 0 {
				timer.Reset(wait)
				continue
			}
			scanning = true
			folders.noteFilled()
			result := scanResult{firstChange: timer.firstChange, emptied: folders.emptied}
			timer.firstChange, folders.emptied = time.Time{}, map[string]os.FileInfo{}
			go func() {
				started := time.Now()
				defer func() {
					if p := recover(); p != nil {
						result.err = fmt.Errorf("scan panicked: %v\n%s", p, debug.Stack())
					}
					result.took = time.Since(started)
					scanned <- result
				}()
				_, result.err = s.runScan(ctx, library.ID, result.emptied)
			}()
		case result := <-scanned:
			scanning = false
			timer.scanned(result.took)
			if result.err != nil {
				for root, info := range result.emptied {
					if _, ok := folders.emptied[root]; !ok {
						folders.emptied[root] = info
					}
				}
			}
			switch {
			case errors.Is(result.err, ErrLibraryScanning):
				// That scan may have been past the changed folder already.
				timer.retry(result.firstChange, watchQuietPeriod)
			case result.err != nil:
				failures++
				pause := retryPause(failures)
				if !timer.firstChange.IsZero() { // more changed meanwhile
					pause = min(pause, watchMaxDelay)
				}
				pause = max(pause, timer.tooEarly())
				log.Printf("[localmedia] scan after changes failed library=%q id=%s, next try in %s at the latest: %v", library.Name, library.ID, pause.Round(time.Second), result.err)
				timer.retry(result.firstChange, pause)
			default:
				failures = 0
				folders.noteFilled()
				log.Printf("[localmedia] scanned after changes library=%q id=%s duration=%s", library.Name, library.ID, result.took.Round(time.Millisecond))
				if again {
					timer.Reset(timer.tooEarly())
				}
			}
			again = false
		}
	}
}

type folderChange int

const (
	noChange folderChange = iota
	fileGrew
	filesChanged
)

// watchedFolders are the folders of one library that are watched: like a
// scan, those under its roots and the ones linked from there.
type watchedFolders struct {
	watcher *fsnotify.Watcher
	folders map[string]struct{}
	roots   map[string]os.FileInfo // nil while a root is not there
	// filled are the roots as they were when files lay in them, emptied those in
	// which something was deleted since the last scan.
	filled, emptied map[string]os.FileInfo
	links           map[string]struct{} // folders that are links
	limited         bool                // the system's limit was reached, and logged
}

func newWatchedFolders(watcher *fsnotify.Watcher, roots []string) *watchedFolders {
	w := &watchedFolders{watcher: watcher, folders: map[string]struct{}{}, roots: map[string]os.FileInfo{}, filled: map[string]os.FileInfo{}, emptied: map[string]os.FileInfo{}, links: map[string]struct{}{}}
	for _, root := range roots {
		w.roots[filepath.Clean(root)] = nil // all known before the first is followed
	}
	for root := range w.roots {
		w.checkRoot(root)
	}
	return w
}

// handle follows folders that come and go, and tells what an event means for
// the library.
func (w *watchedFolders) handle(event fsnotify.Event) folderChange {
	path := filepath.Clean(event.Name)
	isMedia := isVideoFile(path) || IsNZBFile(path)
	switch {
	case event.Has(fsnotify.Create):
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			if w.add(path) {
				return filesChanged
			}
			return noChange
		}
		if isMedia {
			return filesChanged
		}
	case event.Has(fsnotify.Remove), event.Has(fsnotify.Rename):
		if _, ok := w.roots[path]; ok {
			// Nothing to scan while a root is gone.
			w.remove(path)
			w.roots[path] = nil
			return noChange
		}
		w.noteDeleted(path)
		_, isFolder := w.folders[path]
		_, isLink := w.links[path]
		if isFolder || isLink {
			if w.remove(path) {
				// Another link may lead to what was watched under this one.
				for root, info := range w.roots {
					if info != nil {
						w.add(root)
					}
				}
			}
			return filesChanged
		}
		if isMedia {
			return filesChanged
		}
	case event.Has(fsnotify.Write):
		if isMedia {
			return fileGrew
		}
	}
	return noChange
}

// noteDeleted remembers in which root something was deleted. An unmounted drive
// sends no such events, so a root found empty afterwards was emptied. The bare
// folder of a missing drive does not count: no files were in it.
func (w *watchedFolders) noteDeleted(path string) {
	for root, info := range w.roots {
		if info == nil || !pathWithinRoot(root, path) {
			continue
		}
		for same, sameInfo := range w.roots { // roots may lead to one folder
			if sameInfo != nil && os.SameFile(info, sameInfo) && os.SameFile(sameInfo, w.filled[same]) {
				w.emptied[same] = sameInfo
			}
		}
	}
}

// noteFilled remembers the roots with anything in them, when a scan starts and
// when it is done.
func (w *watchedFolders) noteFilled() {
	for root, info := range w.roots {
		if entries, err := os.ReadDir(root); info != nil && err == nil && len(entries) > 0 {
			w.filled[root] = info
		}
	}
}

// checkRoot watches a root folder that is new, back or another one than
// before: a mount hides the folder that was watched, without an event.
func (w *watchedFolders) checkRoot(root string) folderChange {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		w.remove(root)
		w.roots[root] = nil
		return noChange
	}
	before := w.roots[root]
	if before != nil && os.SameFile(before, info) {
		// A drive that was away for a moment is the same as before, but its
		// watches are gone.
		if _, watched := w.folders[root]; !watched || slices.Contains(w.watcher.WatchList(), root) {
			return noChange
		}
	}
	w.remove(root)
	w.roots[root] = info
	hasMedia := w.add(root)
	if !slices.Contains(w.watcher.WatchList(), root) {
		delete(w.folders, root) // it cannot be, or is under another name: no watch to lose
	}
	if hasMedia {
		w.filled[root] = info
		return filesChanged
	}
	return noChange
}

// add watches a folder and those below it, and reports whether there are
// video or NZB files in them. A folder that links make part of the library under
// several paths is watched under the path it has in its own root.
func (w *watchedFolders) add(folder string) (hasMedia bool) {
	if _, isRoot := w.roots[folder]; !isRoot {
		if info, err := os.Lstat(folder); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			w.links[folder] = struct{}{}
		}
	}
	realRoots := make(map[string]string, len(w.roots))
	for root := range w.roots {
		if real, err := filepath.EvalSymlinks(root); err == nil {
			realRoots[root] = real
		}
	}
	visited := map[string]bool{}
	var walk func(dir string)
	walk = func(dir string) {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || visited[real] {
			return
		}
		visited[real] = true
		if own := pathInOwnRoot(realRoots, real); own != "" && own != dir {
			hasMedia = true // a scan may list what is there under this path
			return
		}
		// Watched before it is read: nothing gets in between unseen.
		if err := w.watcher.Add(dir); err != nil {
			w.logAddError(dir, err)
		} else {
			w.folders[dir] = struct{}{}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			isFolder := entry.IsDir()
			if entry.Type()&fs.ModeSymlink != 0 {
				info, err := os.Stat(path)
				isFolder = err == nil && info.IsDir()
				if isFolder {
					w.links[path] = struct{}{}
				}
			}
			if isFolder {
				walk(path)
				continue
			}
			hasMedia = hasMedia || isVideoFile(path) || IsNZBFile(path)
		}
	}
	walk(folder)
	return hasMedia
}

// pathInOwnRoot is the path a real folder has under the innermost root it lies
// in, empty when it lies in none.
func pathInOwnRoot(realRoots map[string]string, real string) string {
	own, ownReal := "", ""
	for root, realRoot := range realRoots {
		if !pathWithinRoot(realRoot, real) {
			continue
		}
		if own == "" || len(realRoot) > len(ownReal) || (realRoot == ownReal && root < own) {
			own, ownReal = root, realRoot
		}
	}
	if own == "" {
		return ""
	}
	below, err := filepath.Rel(ownReal, real)
	if err != nil {
		return ""
	}
	return filepath.Join(own, below)
}

func (w *watchedFolders) logAddError(dir string, err error) {
	if !errors.Is(err, syscall.ENOSPC) {
		log.Printf("[localmedia] cannot watch folder=%q: %v", dir, err)
		return
	}
	if !w.limited {
		w.limited = true
		log.Printf("[localmedia] cannot watch folder=%q and maybe more, only scheduled scans find new files there: %v", dir,
			fmt.Errorf("the system's limit fs.inotify.max_user_watches is reached: %w", err))
	}
}

// remove stops watching a folder and those below it, and reports whether one
// of them is a link.
func (w *watchedFolders) remove(folder string) (hadLink bool) {
	below := folder + string(filepath.Separator)
	for path := range w.folders {
		if path == folder || strings.HasPrefix(path, below) {
			// The watch of a deleted folder is gone already.
			_ = w.watcher.Remove(path)
			delete(w.folders, path)
		}
	}
	for path := range w.links {
		if path == folder || strings.HasPrefix(path, below) {
			delete(w.links, path)
			hadLink = true
		}
	}
	return hadLink
}
