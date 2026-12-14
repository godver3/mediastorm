package remoteaccess

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func (m *IrohHostManager) buildRendezvousPublishCommand(ctx context.Context, code, invite string) *exec.Cmd {
	m.mu.RLock()
	workDir := m.workDir
	m.mu.RUnlock()
	args := []string{"rendezvous-publish", "--code", code, "--invite", invite}
	if binary, ok := resolveIrohBinary(workDir); ok {
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = workDir
		return cmd
	}
	cmd := exec.CommandContext(ctx, "cargo", append([]string{"run", "--"}, args...)...)
	cmd.Dir = workDir
	return cmd
}

func (m *IrohHostManager) stopLocked() error {
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	var err error
	if m.cmd != nil && m.cmd.Process != nil {
		err = m.cmd.Process.Kill()
	}
	m.cmd = nil
	m.invite = ""
	m.state = "stopped"
	m.closeReadyLocked()
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

func (m *IrohHostManager) isRunningLocked() bool {
	return m.cmd != nil && m.cmd.Process != nil && (m.state == "starting" || m.state == "running")
}

func (m *IrohHostManager) closeReadyLocked() {
	if m.ready == nil {
		return
	}
	select {
	case <-m.ready:
	default:
		close(m.ready)
	}
}

func discoverIrohWorkDir() string {
	if override := strings.TrimSpace(os.Getenv("MEDIASTORM_IROH_DIRECT_DIR")); override != "" {
		return override
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	candidates := []string{
		filepath.Join(cwd, "backend", "iroh-host"),
		filepath.Join(cwd, "iroh-host"),
	}
	for _, candidate := range candidates {
		if stat, err := os.Stat(candidate); err == nil && stat.IsDir() {
			abs, err := filepath.Abs(candidate)
			if err == nil {
				return abs
			}
			return candidate
		}
	}
	return ""
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
