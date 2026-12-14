// Package filesize holds the backend's Go file-size rule (check.sh) and the
// test that makes `go test ./...` enforce it.
package filesize

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// observeSources stats every Go file under the backend root. The check runs
// in a subprocess, which the test cache cannot see; touching the files here
// makes a changed, added or removed file invalidate a cached pass.
func observeSources(t *testing.T) {
	t.Helper()
	skip := map[string]bool{".git": true, "cache": true, "bin": true, "third_party": true, "testdata": true, "prerollassets": true, "node_modules": true, "target": true}
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") {
			_, _ = os.Stat(path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk sources: %v", err)
	}
}

// TestGoFilesStayUnderTheLineCap fails when a Go source file passes 500 lines
// (or a baselined file grows). The rule itself lives in check.sh; this only
// runs it, so the cap is checked wherever the tests are.
func TestGoFilesStayUnderTheLineCap(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	if out, err := exec.Command("git", "rev-parse", "--is-inside-work-tree").Output(); err != nil || strings.TrimSpace(string(out)) != "true" {
		t.Skip("not a git checkout (the check lists files with git)")
	}
	observeSources(t)
	if _, err := os.Stat("baseline.txt"); err != nil {
		t.Fatalf("baseline: %v", err)
	}
	out, err := exec.Command(bash, "check.sh").CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		t.Fatalf("file-size check failed:\n%s", text)
	}
	if text != "" {
		t.Log(text)
	}
}
