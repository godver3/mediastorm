package localmedia

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectVideoFilesFollowsSymlinks(t *testing.T) {
	base := t.TempDir()
	store := filepath.Join(base, "store")
	movieDir := filepath.Join(store, "Elf (2003)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(movieDir, "Elf (2003).mkv"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "Krampus (2015).mkv"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(base, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	// symlinked folder, symlinked file, and a cycle back to the library
	must(t, os.Symlink(movieDir, filepath.Join(lib, "Elf (2003)")))
	must(t, os.Symlink(filepath.Join(store, "Krampus (2015).mkv"), filepath.Join(lib, "Krampus (2015).mkv")))
	must(t, os.Symlink(lib, filepath.Join(lib, "loop")))
	// dangling link (target not visible, e.g. unmounted in the container) is skipped
	must(t, os.Symlink("/nonexistent/Gremlins (1984).mkv", filepath.Join(lib, "Gremlins (1984).mkv")))
	// symlinked library root
	rootLink := filepath.Join(base, "christmas_movies")
	must(t, os.Symlink(lib, rootLink))

	files, _, err := collectLibraryFiles(rootLink)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, f := range files {
		got[f.relativePath] = f.sizeBytes
	}
	if len(got) != 2 || got[filepath.Join("Elf (2003)", "Elf (2003).mkv")] != 4096 || got["Krampus (2015).mkv"] != 2048 {
		t.Fatalf("unexpected files: %v", got)
	}
}

func TestCollectVideoFilesFailsWhenEveryVideoLinkIsDangling(t *testing.T) {
	lib := t.TempDir()
	// The links' targets are gone (an unmounted source): an empty result would
	// delete every library item, so the walk must fail instead.
	must(t, os.Symlink("/nonexistent/Elf (2003).mkv", filepath.Join(lib, "Elf (2003).mkv")))
	must(t, os.Symlink("/nonexistent/Krampus (2015).mkv", filepath.Join(lib, "Krampus (2015).mkv")))
	must(t, os.WriteFile(filepath.Join(lib, "notes.txt"), []byte("x"), 0o644))

	files, _, err := collectLibraryFiles(lib)
	if err == nil {
		t.Fatalf("expected an error, got files %v", files)
	}
	if !strings.Contains(err.Error(), "2 unreadable video symlinks") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCollectVideoFilesEmptyOrNonVideoDanglingLinksAreNotErrors(t *testing.T) {
	lib := t.TempDir()
	// A dead poster link and no videos is an empty library, not a missing mount.
	must(t, os.Symlink("/nonexistent/poster.jpg", filepath.Join(lib, "poster.jpg")))
	files, _, err := collectLibraryFiles(lib)
	if err != nil || len(files) != 0 {
		t.Fatalf("collectLibraryFiles = %v, %v; want no files and no error", files, err)
	}
	if files, _, err := collectLibraryFiles(t.TempDir()); err != nil || len(files) != 0 {
		t.Fatalf("empty root = %v, %v", files, err)
	}
}

func TestCollectVideoFilesFailsWhenOnlyFolderIsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	lib := t.TempDir()
	locked := filepath.Join(lib, "Movies")
	must(t, os.MkdirAll(locked, 0o755))
	must(t, os.WriteFile(filepath.Join(locked, "Elf (2003).mkv"), []byte("x"), 0o644))
	must(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	if files, _, err := collectLibraryFiles(lib); err == nil {
		t.Fatalf("expected an error, got files %v", files)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
