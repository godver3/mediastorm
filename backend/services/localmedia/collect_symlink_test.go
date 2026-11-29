package localmedia

import (
	"os"
	"path/filepath"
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
	// symlinked library root
	rootLink := filepath.Join(base, "christmas_movies")
	must(t, os.Symlink(lib, rootLink))

	files, err := collectVideoFiles(rootLink)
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

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
