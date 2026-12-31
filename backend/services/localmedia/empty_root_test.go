package localmedia

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"novastream/models"
)

// TestScanKeepsItemsOfAnEmptyRoot: the empty folder of a drive that is not
// mounted fails the scan, so that the files on the drive stay listed with the
// matches made by hand. A root that never had files, and one with anything in
// it, are scanned as they are.
func TestScanKeepsItemsOfAnEmptyRoot(t *testing.T) {
	s, repo, mounted := newScanTestService(t, models.LocalMediaLibraryTypeMovie)
	drive, unused := t.TempDir(), t.TempDir()
	repo.library.RootPaths = []string{mounted, drive, unused}
	writeTestFile(t, filepath.Join(mounted, "A (2020).mkv"))
	writeTestFile(t, filepath.Join(drive, "B (2020).mkv"))
	scanTestLibrary(t, s)
	if len(repo.items) != 2 {
		t.Fatalf("items %q", itemPaths(repo))
	}
	before := itemPaths(repo)
	for _, item := range repo.items {
		item.MatchedTitleID, item.MatchStatus = "chosen", models.LocalMediaMatchStatusManual
	}

	must(t, os.Remove(filepath.Join(drive, "B (2020).mkv")))
	_, err := s.RunScan(context.Background(), "lib")
	if err == nil || !strings.Contains(err.Error(), drive) || !strings.Contains(err.Error(), "is the media mounted?") {
		t.Fatalf("scan of an empty root: %v", err)
	}
	if repo.library.LastScanStatus != models.LocalMediaScanStatusFailed || repo.library.LastScanError == "" {
		t.Errorf("status %q, error %q", repo.library.LastScanStatus, repo.library.LastScanError)
	}
	if got := itemPaths(repo); !slices.Equal(got, before) {
		t.Fatalf("items %q, want %q", got, before)
	}
	for path, item := range repo.items {
		if item.MatchedTitleID != "chosen" {
			t.Errorf("%s lost its match", path)
		}
	}

	must(t, os.Mkdir(filepath.Join(drive, "emptied on purpose"), 0o755))
	scanTestLibrary(t, s)
	if got := itemPaths(repo); !slices.Equal(got, []string{"A (2020).mkv"}) {
		t.Fatalf("items %q after the folder was emptied on purpose", got)
	}
}

func itemPaths(repo *fakeLocalMediaRepo) []string {
	paths := []string{}
	for path := range repo.items {
		paths = append(paths, filepath.ToSlash(path))
	}
	sort.Strings(paths)
	return paths
}
