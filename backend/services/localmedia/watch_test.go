package localmedia

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"novastream/models"
)

// lockedMediaRepo lets a test look at the items while a watcher scans.
type lockedMediaRepo struct {
	*fakeLocalMediaRepo
	mu      sync.Mutex
	scans   int
	failing int // list calls that fail
}

func (r *lockedMediaRepo) ListAllItemsByLibrary(ctx context.Context, libraryID string) ([]models.LocalMediaItem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failing > 0 {
		r.failing--
		return nil, errors.New("database is away")
	}
	return r.fakeLocalMediaRepo.ListAllItemsByLibrary(ctx, libraryID)
}

func (r *lockedMediaRepo) UpsertItem(ctx context.Context, item *models.LocalMediaItem) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fakeLocalMediaRepo.UpsertItem(ctx, item)
}

func (r *lockedMediaRepo) DeleteItemsNotSeenInScan(ctx context.Context, libraryID, scanID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scans++
	return r.fakeLocalMediaRepo.DeleteItemsNotSeenInScan(ctx, libraryID, scanID)
}

func (r *lockedMediaRepo) state() (paths []string, scans int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return itemPaths(r.fakeLocalMediaRepo), r.scans
}

func startTestWatch(t *testing.T) (*lockedMediaRepo, *Service, func(...models.LocalMediaLibrary), string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("folders are only watched on Linux")
	}
	quiet, longest, growth, rootInterval := watchQuietPeriod, watchMaxDelay, watchGrowthInterval, watchRootInterval
	watchQuietPeriod, watchMaxDelay, watchGrowthInterval, watchRootInterval = 200*time.Millisecond, 800*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	s, fake, root := newScanTestService(t, models.LocalMediaLibraryTypeMovie)
	repo := &lockedMediaRepo{fakeLocalMediaRepo: fake}
	s.repo = repo
	t.Cleanup(func() {
		cancel()
		s.watchers.Wait() // they read the periods
		watchQuietPeriod, watchMaxDelay, watchGrowthInterval, watchRootInterval = quiet, longest, growth, rootInterval
	})
	return repo, s, func(libraries ...models.LocalMediaLibrary) { s.WatchLibraries(ctx, libraries) }, root
}

func waitForItems(t *testing.T, repo *lockedMediaRepo, when string, want ...string) {
	t.Helper()
	slices.Sort(want)
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if got, _ = repo.state(); slices.Equal(got, want) {
			return
		}
	}
	t.Fatalf("%s: items\n%s\nwant\n%s", when, strings.Join(got, "\n"), strings.Join(want, "\n"))
}

// TestWatchScansAfterChanges: files that come, go or move, also in folders
// that are new, moved or linked, show up without a scheduled scan.
func TestWatchScansAfterChanges(t *testing.T) {
	repo, _, watch, root := startTestWatch(t)
	outside := t.TempDir()
	must(t, os.Symlink(outside, filepath.Join(root, "linked")))
	must(t, os.Symlink(root, filepath.Join(root, "loop")))
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)

	writeTestFile(t, filepath.Join(root, "A (2020).mkv"))
	waitForItems(t, repo, "new file", "A (2020).mkv")
	writeTestNZB(t, filepath.Join(root, "Quiet.River.2023.nzb"), "a.rar")
	waitForItems(t, repo, "new NZB", "A (2020).mkv", "Quiet.River.2023.nzb")
	must(t, os.Remove(filepath.Join(root, "Quiet.River.2023.nzb")))
	waitForItems(t, repo, "deleted NZB", "A (2020).mkv")
	writeTestFile(t, filepath.Join(root, "new", "deep", "B (2020).mkv"))
	waitForItems(t, repo, "new folders", "A (2020).mkv", "new/deep/B (2020).mkv")
	must(t, os.Rename(filepath.Join(root, "new"), filepath.Join(root, "moved")))
	waitForItems(t, repo, "moved folder", "A (2020).mkv", "moved/deep/B (2020).mkv")
	writeTestFile(t, filepath.Join(root, "moved", "deep", "C (2020).mkv"))
	waitForItems(t, repo, "new file in a moved folder", "A (2020).mkv", "moved/deep/B (2020).mkv", "moved/deep/C (2020).mkv")
	must(t, os.RemoveAll(filepath.Join(root, "moved")))
	waitForItems(t, repo, "deleted folder", "A (2020).mkv")
	writeTestFile(t, filepath.Join(outside, "D (2020).mkv"))
	waitForItems(t, repo, "linked folder", "A (2020).mkv", "linked/D (2020).mkv")
}

// TestWatchWaitsForQuiet: one scan for a file that is still being written, but
// not a wait without end where files keep coming; other files do not matter.
func TestWatchWaitsForQuiet(t *testing.T) {
	repo, _, watch, root := startTestWatch(t)
	// Well above any stall of a busy machine.
	watchQuietPeriod, watchMaxDelay, watchGrowthInterval = time.Second, 3*time.Second, time.Second
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)

	writeTestFile(t, filepath.Join(root, "A (2020).nfo"))
	time.Sleep(1500 * time.Millisecond)
	if _, scans := repo.state(); scans != 0 {
		t.Fatalf("%d scans after an .nfo file", scans)
	}
	file, err := os.Create(filepath.Join(root, "A (2020).mkv"))
	must(t, err)
	defer file.Close()
	write := func(d time.Duration) {
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			_, err := file.WriteString("video")
			must(t, err)
		}
	}
	write(2 * time.Second)
	if _, scans := repo.state(); scans != 0 {
		t.Fatalf("%d scans while the file was written", scans)
	}
	write(2 * time.Second)
	if _, scans := repo.state(); scans != 1 {
		t.Fatalf("%d scans after the longest wait, want 1", scans)
	}
	// It is listed; that it goes on growing is no reason to scan again and again.
	write(3 * time.Second)
	if _, scans := repo.state(); scans != 1 {
		t.Fatalf("%d scans while the file grew on, want 1", scans)
	}
	time.Sleep(2 * time.Second)
	if _, scans := repo.state(); scans != 2 {
		t.Fatalf("%d scans after the last write, want 2", scans)
	}
}

// TestWatchSparesGrowingFile: a file that grows now and then is scanned once
// in a while only, unlike a new file.
func TestWatchSparesGrowingFile(t *testing.T) {
	repo, _, watch, root := startTestWatch(t)
	watchGrowthInterval = time.Hour
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)
	file, err := os.Create(filepath.Join(root, "A (2020).mkv"))
	must(t, err)
	defer file.Close()
	waitForItems(t, repo, "growing file", "A (2020).mkv")
	time.Sleep(100 * time.Millisecond)
	for range 3 {
		_, err := file.WriteString("video")
		must(t, err)
		time.Sleep(300 * time.Millisecond)
	}
	if _, scans := repo.state(); scans != 1 {
		t.Fatalf("%d scans, want 1", scans)
	}
	writeTestFile(t, filepath.Join(root, "B (2020).mkv"))
	waitForItems(t, repo, "new file", "A (2020).mkv", "B (2020).mkv")
}

// TestWatchSparesMissingMounts: a drive that goes away while a scan is waiting
// does not get its files deleted from the library, also not when a folder on
// another drive changed.
func TestWatchSparesMissingMounts(t *testing.T) {
	repo, s, watch, root := startTestWatch(t)
	second := t.TempDir()
	repo.library.RootPaths = []string{root, second}
	writeTestFile(t, filepath.Join(root, "A (2020).mkv"))
	scanTestLibrary(t, s)
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)

	writeTestFile(t, filepath.Join(second, "B (2020).mkv"))
	away := root + "-away"
	must(t, os.Rename(root, away))
	must(t, os.Mkdir(root, 0o755))
	time.Sleep(700 * time.Millisecond)
	if paths, scans := repo.state(); scans != 1 || len(paths) != 1 {
		t.Fatalf("%d scans, items %q while the drive was away", scans, paths)
	}
	must(t, os.Remove(root))
	must(t, os.Rename(away, root))
	var got []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && len(got) != 2; time.Sleep(20 * time.Millisecond) {
		got, _ = repo.state()
	}
	if len(got) != 2 {
		t.Fatalf("items %q after the drive was back", got)
	}
	// An emptied folder is not a missing drive.
	must(t, os.Remove(filepath.Join(root, "A (2020).mkv")))
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && len(got) != 1; time.Sleep(20 * time.Millisecond) {
		got, _ = repo.state()
	}
	if len(got) != 1 {
		t.Fatalf("items %q after the last file in a folder was deleted", got)
	}
}

// TestWatchRemembersChangesWhileBusy: a new file is not forgotten because
// another scan ran when its turn came, though a second file goes on growing.
func TestWatchRemembersChangesWhileBusy(t *testing.T) {
	repo, s, watch, root := startTestWatch(t)
	file, err := os.Create(filepath.Join(root, "A (2020).mkv"))
	must(t, err)
	defer file.Close()
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)
	if _, err := s.beginScan(context.Background(), "lib"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "B (2020).mkv"))
	time.Sleep(500 * time.Millisecond)
	s.finishScan("lib")
	for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		_, err := file.WriteString("video")
		must(t, err)
	}
	if paths, _ := repo.state(); len(paths) != 2 {
		t.Fatalf("items %q", paths)
	}
}

// TestWatchRetriesFailedScan: a change is not forgotten when its scan fails.
func TestWatchRetriesFailedScan(t *testing.T) {
	repo, _, watch, root := startTestWatch(t)
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)
	repo.mu.Lock()
	repo.failing = 2 // each fails a scan
	repo.mu.Unlock()
	writeTestFile(t, filepath.Join(root, "A (2020).mkv"))
	waitForItems(t, repo, "after failures", "A (2020).mkv")
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if repo.failing != 0 {
		t.Fatalf("%d failures left", repo.failing)
	}
}

// TestWatchedFoldersRoots: a folder that links make part of several roots is
// watched under the path in its own root, whichever root is followed first, so
// that no root looks as if it lost its watch and a deleted link takes none with
// it. A root that did lose its watch is watched again.
func TestWatchedFoldersRoots(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("folders are only watched on Linux")
	}
	base := t.TempDir()
	movies, favourites, all, same := filepath.Join(base, "drive", "movies"), filepath.Join(base, "favourites"), filepath.Join(base, "all"), filepath.Join(base, "same")
	movie := filepath.Join(movies, "A (2020)")
	writeTestFile(t, filepath.Join(movie, "A (2020).mkv"))
	must(t, os.Mkdir(favourites, 0o755))
	must(t, os.Mkdir(all, 0o755))
	must(t, os.Symlink(movie, filepath.Join(favourites, "A (2020)")))
	must(t, os.Symlink(filepath.Join(base, "drive"), filepath.Join(all, "drive"))) // above another root
	must(t, os.Symlink(movies, same))
	for range 10 { // the roots are followed in any order
		watcher, err := fsnotify.NewWatcher()
		must(t, err)
		defer watcher.Close()
		folders := newWatchedFolders(watcher, []string{favourites, all, same, movies})
		watched := watcher.WatchList()
		slices.Sort(watched)
		if want := []string{all, filepath.Join(all, "drive"), movies, movie, favourites}; !slices.Equal(watched, want) {
			t.Fatalf("watching %q, want %q", watched, want)
		}
		for root := range folders.roots {
			if change := folders.checkRoot(root); change != noChange {
				t.Fatalf("change %d of the unchanged root %s", change, root)
			}
		}
		if change := folders.handle(fsnotify.Event{Name: filepath.Join(favourites, "A (2020)"), Op: fsnotify.Remove}); change != filesChanged || folders.emptied[favourites] == nil || folders.emptied[movies] != nil {
			t.Fatalf("change %d after a link was deleted, emptied %v", change, folders.emptied)
		}
		if !slices.Contains(watcher.WatchList(), movie) {
			t.Fatal("the folder is not watched any more after a link to it was deleted")
		}
		must(t, watcher.Remove(movies))
		if change := folders.checkRoot(movies); change != filesChanged || !slices.Contains(watcher.WatchList(), movies) {
			t.Fatalf("change %d, watching %q", change, watcher.WatchList())
		}
	}
}

// TestScanOfEmptiedRoot: an empty root is scanned only when files were seen to
// be deleted in it and it is still the same folder.
func TestScanOfEmptiedRoot(t *testing.T) {
	s, repo, root := newScanTestService(t, models.LocalMediaLibraryTypeMovie)
	file := filepath.Join(root, "A (2020).mkv")
	writeTestFile(t, file)
	scanTestLibrary(t, s)
	must(t, os.Remove(file))
	info, err := os.Stat(root)
	must(t, err)
	another, err := os.Stat(t.TempDir())
	must(t, err)
	for name, emptied := range map[string]map[string]os.FileInfo{
		"nothing deleted": nil, "another folder now": {root: another}, "another root": {root + "2": info},
	} {
		if _, err := s.runScan(context.Background(), "lib", emptied); err == nil || len(repo.items) != 1 {
			t.Errorf("%s: error %v, items %q", name, err, itemPaths(repo))
		}
	}
	if _, err := s.runScan(context.Background(), "lib", map[string]os.FileInfo{root: info}); err != nil || len(repo.items) != 0 {
		t.Errorf("emptied: error %v, items %q", err, itemPaths(repo))
	}
}

func TestRetryPauseGrows(t *testing.T) {
	last := time.Duration(0)
	for failures := 1; failures <= 100; failures++ {
		pause := retryPause(failures)
		if pause < last || pause < watchMaxDelay || pause > watchMaxRetry {
			t.Fatalf("%s after %d failures, %s before", pause, failures, last)
		}
		last = pause
	}
	if last != watchMaxRetry {
		t.Fatalf("%s in the end", last)
	}
}

func TestScanTimerPauses(t *testing.T) {
	timer := newScanTimer()
	defer timer.Stop()
	timer.scanned(2 * time.Second)
	if wait := timer.tooEarly(); wait < 50*time.Second || wait > watchGrowthInterval {
		t.Errorf("a growing file waits %s", wait)
	}
	timer.changed(filesChanged)
	if wait := timer.tooEarly(); wait < 15*time.Second || wait > 20*time.Second {
		t.Errorf("a new file waits %s after a scan of 2s", wait)
	}
	timer.scanned(time.Hour)
	if wait := timer.tooEarly(); wait > 15*time.Minute {
		t.Errorf("waits %s after a long scan", wait)
	}
}

// TestWatchFollowsLibraries: a root that is gone is not scanned, and watched
// again once back; a library no longer asked for is left alone.
func TestWatchFollowsLibraries(t *testing.T) {
	repo, s, watch, root := startTestWatch(t)
	writeTestFile(t, filepath.Join(root, "A (2020).mkv"))
	scanTestLibrary(t, s)
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)
	away := root + "-away"
	must(t, os.Rename(root, away))
	time.Sleep(400 * time.Millisecond)
	must(t, os.Mkdir(root, 0o755)) // the empty folder of a missing mount
	time.Sleep(400 * time.Millisecond)
	if paths, scans := repo.state(); scans != 1 || len(paths) != 1 {
		t.Fatalf("%d scans, items %q while the root was away", scans, paths)
	}
	must(t, os.Remove(root))
	writeTestFile(t, filepath.Join(away, "B (2020).mkv"))
	must(t, os.Rename(away, root))
	waitForItems(t, repo, "root is back", "A (2020).mkv", "B (2020).mkv")
	writeTestFile(t, filepath.Join(root, "C (2020).mkv"))
	waitForItems(t, repo, "new file", "A (2020).mkv", "B (2020).mkv", "C (2020).mkv")

	watch()
	time.Sleep(100 * time.Millisecond)
	_, before := repo.state()
	writeTestFile(t, filepath.Join(root, "D (2020).mkv"))
	time.Sleep(500 * time.Millisecond)
	if _, scans := repo.state(); scans != before {
		t.Fatal("scanned a library that is not watched any more")
	}
	watch(*repo.library)
	time.Sleep(200 * time.Millisecond)
	writeTestFile(t, filepath.Join(root, "E (2020).mkv"))
	waitForItems(t, repo, "watched again", "A (2020).mkv", "B (2020).mkv", "C (2020).mkv", "D (2020).mkv", "E (2020).mkv")
}

// TestWatchedFoldersTwoLinks: a folder two links lead to is still watched after
// one of them was deleted.
func TestWatchedFoldersTwoLinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("folders are only watched on Linux")
	}
	root, elsewhere := t.TempDir(), t.TempDir()
	watcher, err := fsnotify.NewWatcher()
	must(t, err)
	defer watcher.Close()
	folders := newWatchedFolders(watcher, []string{root})
	for _, link := range []string{"a", "b"} { // made while the root is watched
		must(t, os.Symlink(elsewhere, filepath.Join(root, link)))
		folders.handle(fsnotify.Event{Name: filepath.Join(root, link), Op: fsnotify.Create})
	}
	must(t, os.Remove(filepath.Join(root, "a")))
	folders.handle(fsnotify.Event{Name: filepath.Join(root, "a"), Op: fsnotify.Remove})
	if !slices.Contains(watcher.WatchList(), filepath.Join(root, "b")) {
		t.Fatalf("watching %q", watcher.WatchList())
	}
}

// TestWatchedFoldersEmptied: something deleted empties a root under each of its
// names, but not a folder that never had files, such as that of a missing drive.
func TestWatchedFoldersEmptied(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("folders are only watched on Linux")
	}
	base := t.TempDir()
	root, same, bare := filepath.Join(base, "root"), filepath.Join(base, "same"), filepath.Join(base, "bare")
	writeTestFile(t, filepath.Join(root, "A (2020).mkv"))
	must(t, os.Symlink(root, same))
	must(t, os.Mkdir(bare, 0o755))
	watcher, err := fsnotify.NewWatcher()
	must(t, err)
	defer watcher.Close()
	folders := newWatchedFolders(watcher, []string{root, same, bare})
	for _, folder := range []string{root, bare} {
		folders.handle(fsnotify.Event{Name: filepath.Join(folder, "A (2020).mkv"), Op: fsnotify.Remove})
	}
	if folders.emptied[root] == nil || folders.emptied[same] == nil || folders.emptied[bare] != nil {
		t.Fatalf("emptied %v", folders.emptied)
	}
	writeTestFile(t, filepath.Join(bare, "B (2020).mkv"))
	folders.noteFilled()
	folders.handle(fsnotify.Event{Name: filepath.Join(bare, "B (2020).mkv"), Op: fsnotify.Remove})
	if folders.emptied[bare] == nil {
		t.Fatal("a root that had files at the last scan was not emptied")
	}
}
