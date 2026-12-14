package importer

import (
	"io"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// streamParsePAR2 streams through PAR2 content looking for file description packets
func (d *Deobfuscator) streamParsePAR2(r io.Reader, targetFilename string) string {
	maxPackets := 50 // Limit the number of packets to process
	packetCount := 0

	for packetCount < maxPackets {
		// Parse packet header
		header, err := d.parsePAR2Header(r)
		if err != nil {
			d.log.Debug("Failed to parse PAR2 header or reached end", "error", err)
			break
		}

		packetCount++
		d.log.Debug("Found PAR2 packet",
			"type", string(header.Type[:]),
			"length", header.Length)

		// Check if this is a file description packet
		expectedFileDescType := [16]byte{'P', 'A', 'R', ' ', '2', '.', '0', 0, 'F', 'i', 'l', 'e', 'D', 'e', 's', 'c'}
		if header.Type == expectedFileDescType {
			d.log.Debug("Processing file description packet", "length", header.Length)

			// Parse file description packet
			fileDesc, err := d.parseFileDescPacket(r, header.Length)
			if err != nil {
				d.log.Debug("Failed to parse file description packet", "error", err)
				// Skip to next packet
				continue
			}

			d.log.Debug("Found filename in PAR2",
				"filename", fileDesc.Filename,
				"file_length", fileDesc.FileLength)

			// Check if this filename looks less obfuscated than target
			if fileDesc.Filename != "" &&
				fileDesc.Filename != targetFilename &&
				!IsProbablyObfuscated(fileDesc.Filename) {
				d.log.Debug("Found better filename in PAR2",
					"original", targetFilename,
					"par2_filename", fileDesc.Filename)
				return fileDesc.Filename
			}

			// Even if obfuscated, if it's different, it might be useful
			if fileDesc.Filename != "" && fileDesc.Filename != targetFilename {
				d.log.Debug("Found alternative filename in PAR2 (may still be obfuscated)",
					"filename", fileDesc.Filename)
				// Continue looking for better options but remember this one
			}
		} else {
			// Skip non-file-description packets by reading the remaining content
			remainingBytes := header.Length - 64 // Header is 64 bytes
			if remainingBytes > 0 {
				if err := d.skipBytes(r, remainingBytes); err != nil {
					d.log.Debug("Failed to skip packet content", "error", err)
					break
				}
			}
		}
	}

	d.log.Debug("Completed PAR2 parsing", "packets_processed", packetCount)
	return ""
}

// par2MaxCompletenessPackets bounds packet iteration when collecting the full file
// list from a PAR2 stream, guarding against malformed/huge inputs.
const par2MaxCompletenessPackets = 100000

// collectAllPar2FileDescriptors streams through a PAR2 byte stream and returns every
// unique FileDesc it declares (deduplicated by FileID). Unlike streamParsePAR2 — which
// returns the first usable filename for deobfuscation — this collects the complete
// recovery-set file list (names + lengths) used for completeness verification. Parsing
// stops at the first malformed packet, returning whatever was gathered so far, so a
// truncated index still yields the descriptors that were readable.
func (d *Deobfuscator) collectAllPar2FileDescriptors(r io.Reader) []PAR2FileDesc {
	fileDescType := [16]byte{'P', 'A', 'R', ' ', '2', '.', '0', 0, 'F', 'i', 'l', 'e', 'D', 'e', 's', 'c'}
	seen := make(map[[16]byte]struct{})
	var out []PAR2FileDesc

	for i := 0; i < par2MaxCompletenessPackets; i++ {
		header, err := d.parsePAR2Header(r)
		if err != nil {
			break
		}
		if header.Length < 64 {
			break // malformed: packet shorter than its own header
		}
		if header.Type == fileDescType {
			desc, err := d.parseFileDescPacket(r, header.Length)
			if err != nil {
				break
			}
			if _, dup := seen[desc.FileID]; dup {
				continue
			}
			seen[desc.FileID] = struct{}{}
			if strings.TrimSpace(desc.Filename) != "" {
				out = append(out, *desc)
			}
		} else if err := d.skipBytes(r, header.Length-64); err != nil {
			break
		}
	}
	return out
}

// isProbablyObfuscated returns true if the filename (or full path) appears to be
// obfuscated, following heuristics translated from the provided Python logic.
// Default outcome is true (assume obfuscated) unless clear patterns indicate otherwise.
//
// Python reference logic summary:
// 1. Definitely obfuscated patterns:
//   - Exactly 32 lowercase hex chars
//   - 40+ chars consisting only of lowercase hex or dots
//   - Contains a 30+ lowercase hex substring AND at least two bracketed words [Word]
//   - Starts with "abc.xyz"
//
// 2. Clearly NOT obfuscated patterns:
//   - At least 2 uppercase, 2 lowercase, and 1 space/dot/underscore
//   - At least 3 space/dot/underscore characters
//   - Letters (upper+lower) >= 4, digits >= 4, and at least 1 space/dot/underscore
//   - Starts with capital, has >2 lowercase, and upper/lower ratio <= 0.25
//
// 3. Otherwise: obfuscated.
// IsProbablyObfuscated returns true if the provided filename/path appears obfuscated.
// See detailed heuristic description above.
func IsProbablyObfuscated(input string) bool {
	logger := slog.Default()

	// Extract filename then its basename without extension
	filename := filepath.Base(input)
	ext := filepath.Ext(filename)
	filebasename := strings.TrimSuffix(filename, ext)
	if filebasename == "" { // empty name -> treat as obfuscated default
		return true
	}

	// Compile (or reuse) regexes (precompiled at first call via package-level vars could optimize; kept inline for clarity)
	if matched, _ := regexp.MatchString(`^[a-f0-9]{32}$`, filebasename); matched {
		return true
	}

	if matched, _ := regexp.MatchString(`^[a-f0-9.]{40,}$`, filebasename); matched {
		return true
	}

	// Contains 30+ hex substring AND at least two [Word] occurrences
	has30Hex, _ := regexp.MatchString(`[a-f0-9]{30}`, filebasename)
	bracketWords := regexp.MustCompile(`\[\w+\]`).FindAllString(filebasename, -1)
	if has30Hex && len(bracketWords) >= 2 {
		return true
	}

	if strings.HasPrefix(filebasename, "abc.xyz") { // ^abc\.xyz
		return true
	}

	// Counts for non-obfuscated heuristics
	var digits, uppers, lowers, spacesDots int
	for _, r := range filebasename {
		switch {
		case unicode.IsDigit(r):
			digits++
		case unicode.IsUpper(r):
			uppers++
		case unicode.IsLower(r):
			lowers++
		}
		if r == ' ' || r == '.' || r == '_' { // space-like set
			spacesDots++
		}
	}

	// Not obfuscated heuristics
	if uppers >= 2 && lowers >= 2 && spacesDots >= 1 {
		return false
	}
	if spacesDots >= 3 {
		return false
	}
	if (uppers+lowers) >= 4 && digits >= 4 && spacesDots >= 1 {
		return false
	}
	// Starts with capital, mostly lowercase
	firstRune, _ := utf8.DecodeRuneInString(filebasename)
	if unicode.IsUpper(firstRune) && lowers > 2 && (lowers > 0) && float64(uppers)/float64(lowers) <= 0.25 {
		return false
	}

	logger.Debug("obfuscation check: default -> obfuscated", "basename", filebasename)
	return true
}

// removePar2VolumeIndicators removes PAR2 volume patterns from filenames
// Patterns like: .vol-01, .vol01, .vol001 etc. before the extension
func (d *Deobfuscator) removePar2VolumeIndicators(filename string) string {
	// Get extension
	ext := filepath.Ext(filename)
	if ext == "" {
		return filename
	}

	// Remove extension to work with base name
	baseName := strings.TrimSuffix(filename, ext)

	// Common PAR2 volume patterns to remove:
	// - .vol-01, .vol-001, .vol-0001
	// - .vol01, .vol001, .vol0001
	// - .part01, .part001
	patterns := []string{
		`\.vol-\d+$`,   // .vol-01, .vol-001, etc.
		`\.vol\d+$`,    // .vol01, .vol001, etc.
		`\.part-?\d+$`, // .part01, .part-01, etc.
	}

	cleaned := baseName
	for _, pattern := range patterns {
		re := regexp.MustCompile(pattern)
		if re.MatchString(cleaned) {
			cleaned = re.ReplaceAllString(cleaned, "")
			d.log.Debug("Removed PAR2 volume indicator",
				"original", baseName,
				"cleaned", cleaned,
				"pattern", pattern)
			break
		}
	}

	return cleaned + ext
}
