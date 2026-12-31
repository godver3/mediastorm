package localmedia

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"novastream/models"
)

// newScanTestService is a service with one empty library, "lib", in a folder of
// its own. Its files are not probed.
func newScanTestService(t *testing.T, libraryType models.LocalMediaLibraryType) (*Service, *fakeLocalMediaRepo, string) {
	t.Helper()
	root := t.TempDir()
	now := time.Now().UTC()
	repo := &fakeLocalMediaRepo{library: &models.LocalMediaLibrary{ID: "lib", Name: "Library", Type: libraryType, RootPath: root,
		CreatedAt: now, UpdatedAt: now}, items: map[string]*models.LocalMediaItem{}}
	return &Service{repo: repo, scans: map[string]scanState{}, ffprobePath: "no-ffprobe-here"}, repo, root
}

func scanTestLibrary(t *testing.T, s *Service) {
	t.Helper()
	if _, err := s.RunScan(context.Background(), "lib"); err != nil {
		t.Fatal(err)
	}
}

// writeTestFile writes a file and the folders it lies in.
func writeTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
}
