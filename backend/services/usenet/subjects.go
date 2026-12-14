package usenet

import (
	"strings"

	"novastream/config"
)

func subjectFileName(subject string) string {
	name := strings.ToLower(extractSubjectFileName(subject))
	if name == "" {
		name = strings.ToLower(subject)
	}
	return name
}

// isIgnoredSubject reports files that never carry the release: repair and
// check files, info files and pictures.
func isIgnoredSubject(subject string) bool {
	name := subjectFileName(subject)
	for _, suffix := range []string{
		".par2", ".sfv", ".srr", ".srs", ".nfo", ".txt", ".url",
		".jpg", ".jpeg", ".png", ".gif", ".bmp",
	} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func isLikelyPayloadSubject(subject string) bool {
	if isIgnoredSubject(subject) {
		return false
	}
	name := subjectFileName(subject)
	for _, suffix := range []string{
		".mkv", ".mp4", ".m4v", ".avi", ".mov", ".wmv", ".ts", ".m2ts", ".iso",
		".rar", ".7z", ".zip",
	} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return isSplitArchiveName(name)
}

func primariesFirst(providers []config.UsenetSettings) []config.UsenetSettings {
	out := make([]config.UsenetSettings, 0, len(providers))
	for _, backup := range []bool{false, true} {
		for _, p := range providers {
			if p.Backup == backup {
				out = append(out, p)
			}
		}
	}
	return out
}

// probeWeight is the share of probeSem one probe takes: health checks run
// at most a quarter of the configured connections at once (2 to 16).
func probeWeight(providers []config.UsenetSettings) int64 {
	conns := 0
	for _, p := range providers {
		conns += p.Connections
	}
	limit := min(max(conns/4, 2), maxConcurrentProbes)
	return probeSemSize / int64(limit)
}
