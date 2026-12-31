package localmedia

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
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
