package handlers

import (
	"os"
	"strings"
)

func isTranslatableVTTLine(lines []string, idx int) bool {
	line := strings.TrimSpace(lines[idx])
	if line == "" {
		return false
	}
	if line == "WEBVTT" || strings.HasPrefix(line, "WEBVTT ") {
		return false
	}
	if strings.Contains(line, "-->") {
		return false
	}
	if strings.HasPrefix(line, "NOTE") || strings.HasPrefix(line, "STYLE") || strings.HasPrefix(line, "REGION") {
		return false
	}
	if strings.HasPrefix(line, "X-TIMESTAMP-MAP=") {
		return false
	}
	// Cue identifier lines are optional lines directly before a timestamp
	// and typically follow a blank separator line. Do not skip subtitle text lines.
	next := nextNonEmptyLine(lines, idx+1)
	if next != "" && strings.Contains(next, "-->") {
		prev := ""
		if idx > 0 {
			prev = strings.TrimSpace(lines[idx-1])
		}
		if idx == 0 || prev == "" {
			return false
		}
	}
	return true
}

func nextNonEmptyLine(lines []string, from int) string {
	for i := from; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "" {
			return strings.TrimSpace(lines[i])
		}
	}
	return ""
}

func writeFileAtomic(path string, content []byte) error {
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, content, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
