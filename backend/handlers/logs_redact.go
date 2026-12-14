package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

func stableDiagnosticHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

func redactLogUploadContent(content string) string {
	for _, redaction := range logRedactionPatterns {
		content = redaction.pattern.ReplaceAllString(content, redaction.replacement)
	}
	return redactLikelySecretTokens(content)
}

func redactLikelySecretTokens(content string) string {
	return likelySecretTokenPattern.ReplaceAllStringFunc(content, func(token string) string {
		if isLikelySecretToken(token) {
			return logRedacted
		}
		return token
	})
}

func isLikelySecretToken(token string) bool {
	if len(token) < 32 {
		return false
	}

	var hasLetter, hasDigit bool
	unique := make(map[rune]struct{}, len(token))
	for _, r := range token {
		switch {
		case r >= 'A' && r <= 'Z':
			hasLetter = true
		case r >= 'a' && r <= 'z':
			hasLetter = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
		unique[r] = struct{}{}
	}

	return hasLetter && hasDigit && len(unique) >= 12
}

func (h *LogsHandler) readBackendLogEntries(limit int) ([]logEntry, error) {
	if h.logFile == "" {
		return nil, fmt.Errorf("log file not configured")
	}

	file, err := os.Open(h.logFile)
	if err != nil {
		return nil, fmt.Errorf("could not open log file %s: %w", h.logFile, err)
	}
	defer file.Close()

	lines, err := readLastNLines(file, limit)
	if err != nil {
		return nil, err
	}

	entries := make([]logEntry, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		entries = append(entries, logEntry{
			Origin:    "backend",
			Timestamp: parseLogTimestamp(line, time.Time{}),
			Line:      line,
		})
	}

	return entries, nil
}

func (h *LogsHandler) readFrontendLogEntries(limit int, clientID string) ([]logEntry, error) {
	summaries, err := h.ListFrontendLogSummaries()
	if err != nil {
		return nil, err
	}

	entries := make([]logEntry, 0, limit)
	for _, summary := range summaries {
		if clientID != "" && summary.ClientID != clientID {
			continue
		}
		snapshot, err := h.GetFrontendLogSnapshot(summary.ClientID)
		if err != nil {
			continue
		}

		lines := strings.Split(snapshot.FrontendLogs, "\n")
		var currentTimestamp time.Time
		var currentTimestampLabel string
		for _, rawLine := range lines {
			if strings.TrimSpace(rawLine) == "" {
				continue
			}
			lineTimestamp := parseLogTimestamp(rawLine, time.Time{})
			hasOwnTimestamp := !lineTimestamp.IsZero()
			if hasOwnTimestamp {
				// Clients stamp lines in UTC; show them in the server's
				// configured zone (TZ) so they line up with backend lines.
				rawLine = localizeLeadingLogTimestamp(rawLine)
				currentTimestamp = lineTimestamp
				currentTimestampLabel = visibleLogTimestamp(rawLine, lineTimestamp)
			} else if !currentTimestamp.IsZero() {
				lineTimestamp = currentTimestamp
			} else {
				lineTimestamp = snapshot.UploadedAt
				currentTimestampLabel = snapshot.UploadedAt.In(logDisplayLocation()).Format(time.RFC3339Nano)
			}
			entries = append(entries, logEntry{
				Origin:    "frontend",
				ClientID:  snapshot.ClientID,
				Timestamp: lineTimestamp,
				Line:      decorateFrontendLogLine(snapshot, rawLine, currentTimestampLabel, hasOwnTimestamp),
			})
		}
	}

	sort.SliceStable(entries, func(i, j int) bool {
		aHasTime := !entries[i].Timestamp.IsZero()
		bHasTime := !entries[j].Timestamp.IsZero()
		switch {
		case aHasTime && bHasTime:
			return entries[i].Timestamp.After(entries[j].Timestamp)
		case aHasTime:
			return true
		case bHasTime:
			return false
		default:
			return entries[i].Line > entries[j].Line
		}
	})

	if len(entries) > limit {
		entries = entries[:limit]
	}

	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].Timestamp.Before(entries[j].Timestamp)
	})

	return entries, nil
}

func (h *LogsHandler) readAggregatedFrontendLogs(limit int, clientID string) (string, []frontendLogSummary, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", nil, nil
	}
	includeAllClients := clientID == "*"

	summaries, err := h.ListFrontendLogSummaries()
	if err != nil {
		return "", nil, err
	}
	if !includeAllClients {
		filtered := make([]frontendLogSummary, 0, 1)
		for _, summary := range summaries {
			if summary.ClientID == clientID {
				filtered = append(filtered, summary)
			}
		}
		if len(filtered) == 0 {
			return "", nil, fmt.Errorf("frontend logs not found for client %q", clientID)
		}
		summaries = filtered
	} else {
		clientID = ""
	}

	entries, err := h.readFrontendLogEntries(limit, clientID)
	if err != nil {
		return "", nil, err
	}

	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, entry.Line)
	}

	return strings.Join(lines, "\n"), summaries, nil
}

func lastNLogLines(logs string, limit int) string {
	if limit <= 0 || strings.TrimSpace(logs) == "" {
		return ""
	}
	lines := strings.Split(strings.TrimRight(logs, "\r\n"), "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return strings.Join(lines, "\n")
}

func decorateFrontendLogLine(snapshot *frontendLogSnapshot, rawLine, timestampLabel string, hasOwnTimestamp bool) string {
	tag := fmt.Sprintf("frontend:%s", truncateLogIdentifier(snapshot.ClientID))
	if snapshot.DeviceType != "" {
		tag = fmt.Sprintf("%s:%s", tag, strings.ReplaceAll(strings.ToLower(snapshot.DeviceType), " ", "-"))
	}

	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" {
		return fmt.Sprintf("[%s]", tag)
	}
	if !hasOwnTimestamp {
		return fmt.Sprintf("[%s] %s [CONT ] %s", tag, timestampLabel, trimmed)
	}

	if strings.HasPrefix(trimmed, "[") {
		if idx := strings.Index(trimmed, "]"); idx != -1 {
			return trimmed[:idx+1] + " [" + tag + "]" + trimmed[idx+1:]
		}
	}

	return fmt.Sprintf("[%s] %s", tag, trimmed)
}

func visibleLogTimestamp(line string, parsed time.Time) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return parsed.In(logDisplayLocation()).Format(time.RFC3339Nano)
	}
	if strings.HasPrefix(line, "[") {
		if end := strings.Index(line, "]"); end > 1 {
			candidate := strings.TrimSpace(line[1:end])
			if !parseLogTimestamp(candidate, time.Time{}).IsZero() {
				return candidate
			}
		}
	}
	if fields := strings.Fields(line); len(fields) > 0 {
		candidate := strings.Trim(fields[0], "[]")
		if _, err := time.Parse(time.RFC3339Nano, candidate); err == nil {
			return candidate
		}
	}
	if len(line) >= 19 {
		candidate := line[:19]
		for _, layout := range []string{"2006/01/02 15:04:05", "2006-01-02 15:04:05"} {
			if _, err := time.Parse(layout, candidate); err == nil {
				return candidate
			}
		}
	}
	return parsed.In(logDisplayLocation()).Format(time.RFC3339Nano)
}

// logDisplayLocation is the zone log timestamps are rendered in: the server's
// local zone, which honours the container's TZ setting. Tests may override it.
var logDisplayLocation = func() *time.Location { return time.Local }

// localizeLeadingLogTimestamp rewrites a line's leading RFC 3339 timestamp
// (bare or bracketed) into logDisplayLocation, keeping the rest verbatim.
// Lines without a zoned leading timestamp are returned unchanged.
func localizeLeadingLogTimestamp(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	indent := line[:len(line)-len(trimmed)]
	start, end := 0, strings.IndexAny(trimmed, " \t")
	if end < 0 {
		end = len(trimmed)
	}
	if strings.HasPrefix(trimmed, "[") {
		closeIdx := strings.Index(trimmed, "]")
		if closeIdx < 0 {
			return line
		}
		start, end = 1, closeIdx
	}
	token := strings.TrimSpace(trimmed[start:end])
	ts, err := time.Parse(time.RFC3339Nano, token)
	if err != nil {
		return line
	}
	localized := ts.In(logDisplayLocation()).Format(time.RFC3339Nano)
	return indent + trimmed[:start] + localized + trimmed[end:]
}

func parseLogTimestamp(line string, fallback time.Time) time.Time {
	line = strings.TrimSpace(line)
	if line == "" {
		return fallback
	}

	candidates := []string{}
	if fields := strings.Fields(line); len(fields) > 0 {
		candidates = append(candidates, strings.Trim(fields[0], "[]"))
	}
	if strings.HasPrefix(line, "[") {
		if end := strings.Index(line, "]"); end > 1 {
			candidates = append(candidates, line[1:end])
		}
	}
	if len(line) >= 19 {
		candidates = append(candidates, line[:19])
	}

	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006/01/02 15:04:05",
		"2006-01-02 15:04:05",
	}

	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		for _, layout := range layouts {
			// Zone-less backend lines (Go's log package) are written in the
			// server's local zone, not UTC; parse them there so they sort
			// correctly against zoned frontend lines.
			if ts, err := time.ParseInLocation(layout, candidate, logDisplayLocation()); err == nil {
				return ts
			}
		}
	}

	return fallback
}

func truncateLogIdentifier(value string) string {
	value = strings.TrimSpace(value)
	if len(value) <= 8 {
		return value
	}
	return value[:8]
}

func readLastNLines(file *os.File, n int) ([]string, error) {
	// Get file size
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}

	if stat.Size() == 0 {
		return nil, nil
	}

	// Read file in chunks from the end
	const chunkSize = 64 * 1024
	var lines []string
	var leftover []byte

	position := stat.Size()

	for position > 0 && len(lines) < n {
		readSize := int64(chunkSize)
		if position < readSize {
			readSize = position
		}
		position -= readSize
		atEndOfFile := position+readSize == stat.Size()

		chunk := make([]byte, readSize)
		_, err := file.ReadAt(chunk, position)
		if err != nil && err != io.EOF {
			return nil, err
		}

		// Prepend any leftover from previous iteration
		chunk = append(chunk, leftover...)

		// Split into lines
		chunkLines := bytes.Split(chunk, []byte("\n"))

		// The first element might be a partial line
		leftover = chunkLines[0]

		// Add complete lines in reverse order
		for i := len(chunkLines) - 1; i > 0; i-- {
			line := string(bytes.TrimRight(chunkLines[i], "\r"))
			if atEndOfFile && i == len(chunkLines)-1 && line == "" {
				continue
			}
			if line != "" || i == len(chunkLines)-1 {
				lines = append([]string{line}, lines...)
			}
			if len(lines) >= n {
				break
			}
		}
	}

	// Add any remaining leftover as the first line
	if len(leftover) > 0 && len(lines) < n {
		lines = append([]string{string(leftover)}, lines...)
	}

	// Trim to exactly n lines
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}

	return lines, nil
}

func (h *LogsHandler) submitToPaste(content string) (string, error) {
	var lastErr error
	client := &http.Client{Timeout: 30 * time.Second}

	for _, service := range pasteServices {
		h.logger.Printf("[logs] Trying paste service: %s", service.name)

		url, err := h.tryPasteService(client, service, content)
		if err != nil {
			h.logger.Printf("[logs] %s failed: %v", service.name, err)
			lastErr = fmt.Errorf("%s: %w", service.name, err)
			continue
		}

		h.logger.Printf("[logs] Successfully uploaded to %s", service.name)
		return url, nil
	}

	return "", fmt.Errorf("all paste services failed, last error: %v", lastErr)
}
