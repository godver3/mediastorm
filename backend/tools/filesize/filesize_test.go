// Package filesize holds the backend's Go file-size rule (check.sh) and the
// test that makes `go test ./...` enforce it.
package filesize

import (
	"os/exec"
	"strings"
	"testing"
)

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
	out, err := exec.Command(bash, "check.sh").CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		t.Fatalf("file-size check failed:\n%s", text)
	}
	if text != "" {
		t.Log(text)
	}
}
