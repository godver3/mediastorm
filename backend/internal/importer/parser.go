package importer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/javi11/nzbparser"
	"golang.org/x/sync/errgroup"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/pool"
)

// minConcurrentNZBFileParsers is the floor for yEnc header-fetch concurrency in
// file parsers: a resolve always runs at least this many file parsers in
// parallel. Combined with parallelYEncFetchesPerParser, that floors the number
// of in-flight header fetches at the historical fixed width (4 file parsers x 1
// fetch), so we never regress below it. The pool backpressures the actual
// connection usage, so exceeding the floor is always safe.
const minConcurrentNZBFileParsers = 2

// parallelYEncFetchesPerParser is the worst-case number of concurrent yEnc
// header fetches a single file parser may issue: parseFileWithContext fetches
// the first and the final segment headers concurrently.
const parallelYEncFetchesPerParser = 2

// defaultMaxConcurrentNZBFileParsers is the hard cap on per-title yEnc header
// file-parser concurrency when settings don't override it. It bounds how many
// NNTP header round-trips a single resolve can issue at once, even when the pool
// has many free connections.
const defaultMaxConcurrentNZBFileParsers = 16

// defaultParserShareDivisor spreads a resolve's yEnc header fetches across 1/N
// of the pool's currently-free connections (1/4 by default) so that several
// concurrent requests can each parallelize without any one of them filling the
// pool.
const defaultParserShareDivisor = 4

// NzbType represents the type of NZB content
type NzbType string

const (
	NzbTypeSingleFile NzbType = "single_file"
	NzbTypeMultiFile  NzbType = "multi_file"
	NzbTypeRarArchive NzbType = "rar_archive"
	NzbType7zArchive  NzbType = "7z_archive"
	NzbTypeStrm       NzbType = "strm_file"
)

// ParsedNzb contains the parsed NZB data and extracted metadata
type ParsedNzb struct {
	Path          string
	Filename      string
	TotalSize     int64
	Type          NzbType
	Files         []ParsedFile
	SegmentsCount int
	SegmentSize   int64
	// Par2Files holds the PAR2 files that were filtered out of Files. They carry no
	// playable content but their FileDesc packets enumerate the recovery set, used for
	// completeness verification. Only identity fields (Filename/Segments/Groups) are
	// populated — these are not yEnc-normalized like Files.
	Par2Files []ParsedFile

	// retryable is set when the import had to leave out an archive for a reason
	// that may pass, so its result must not be reused.
	retryable bool
}

// ParsedFile represents a file extracted from the NZB
type ParsedFile struct {
	Subject      string
	Filename     string
	Size         int64
	Segments     []*metapb.SegmentData
	Groups       []string
	IsRarArchive bool
	Is7zArchive  bool
	Encryption   metapb.Encryption // Encryption type (e.g., "rclone"), nil if not encrypted
	Password     string            // Password from NZB meta, nil if not encrypted
	Salt         string            // Salt from NZB meta, nil if not encrypted

	// broken is why this volume cannot be used. The parser keeps such a volume
	// when the release holds other archives that may still be fine.
	broken error

	// unnamed is set when the articles could not be asked for the name of the
	// file for now. Filename is then the one in the NZB, which may differ.
	unnamed bool
}

var (
	// Pattern to detect RAR files
	rarPattern = regexp.MustCompile(`(?i)\.r(ar|\d+)$|\.part\d+\.rar$`)
	// Pattern to detect 7z files (including multipart .7z.001, .7z.002, etc.)
	sevenZipPattern = regexp.MustCompile(`(?i)\.7z(\.\d+)?$`)
	// Pattern to detect PAR2 files
	par2Pattern = regexp.MustCompile(`(?i)\.par2$|\.p\d+$|\.vol\d+\+\d+\.par2$`)
	// Pattern to detect optional recovery/parity volumes (PAR2 parity + RAR .rev recovery).
	// These exist only to repair damaged content; the main archive extracts without them.
	// If their articles are missing we can still play the content, so parse failures on
	// these files must never abort the whole import.
	// Matches a .par2 or .rev extension at a token boundary (end of string or
	// followed by a non-alphanumeric char) so it works on both bare filenames
	// ("Movie.part002.rev") and raw NZB subjects ("... \"Movie.part002.rev\" -").
	recoveryPattern = regexp.MustCompile(`(?i)\.(par2|rev)($|[^a-z0-9])`)
	// Matches a RAR volume in either a bare filename or a longer NZB subject. Unlike
	// rarPattern, this deliberately accepts a trailing quote/space so it can identify
	// subjects such as `"movie.part001.rar" yEnc (1/100)` before yEnc headers exist.
	rarVolumeTokenPattern = regexp.MustCompile(`(?i)(?:\.part\d+\.rar|\.rar|\.r\d+)($|[^a-z0-9])`)
)

var (
	// Matches each <file ...> opening tag in an NZB.
	nzbFileTagRE = regexp.MustCompile(`(?is)<file\b[^>]*>`)
	// Captures the value of the poster / subject attribute within a <file> tag.
	nzbPosterAttrRE  = regexp.MustCompile(`(?is)\bposter\s*=\s*"([^"]*)"`)
	nzbSubjectAttrRE = regexp.MustCompile(`(?is)\bsubject\s*=\s*"([^"]*)"`)
	// A poster value that actually carries the file description (yEnc part info and/or a
	// quoted filename), signalling a malformed NZB whose subject was left empty/absent.
	nzbPosterLooksLikeSubjectRE = regexp.MustCompile(`(?i)yenc|&quot;|"|\.par2|\.rar|\.rev`)
)

// normalizeNzbSubjects repairs malformed NZBs that store the file description (filename + yEnc
// part info) in the <file> element's poster attribute while leaving subject empty or absent.
// nzbparser derives filenames from subject AND de-duplicates files keyed on subject, so an
// empty subject both loses the filename and collapses every such file into a single unusable
// blob (all segments merged). When we detect a poster that looks like a real subject, we copy
// it into subject so each file parses with its correct, unique name. Standard NZBs (non-empty
// subject) are left untouched. Returns the possibly-rewritten bytes and the number of files fixed.
func normalizeNzbSubjects(raw []byte) ([]byte, int) {
	fixed := 0
	out := nzbFileTagRE.ReplaceAllFunc(raw, func(tag []byte) []byte {
		subjIdx := nzbSubjectAttrRE.FindSubmatchIndex(tag)
		if subjIdx != nil && len(bytes.TrimSpace(tag[subjIdx[2]:subjIdx[3]])) > 0 {
			return tag // standard NZB: subject already present
		}
		posterMatch := nzbPosterAttrRE.FindSubmatch(tag)
		if posterMatch == nil {
			return tag
		}
		poster := posterMatch[1]
		if len(bytes.TrimSpace(poster)) == 0 || !nzbPosterLooksLikeSubjectRE.Match(poster) {
			return tag // poster is an ordinary uploader id, not a file description
		}
		fixed++
		if subjIdx != nil {
			// Replace the empty subject="" value in place (avoids regexp $-expansion).
			newTag := make([]byte, 0, len(tag)+len(poster))
			newTag = append(newTag, tag[:subjIdx[2]]...)
			newTag = append(newTag, poster...)
			newTag = append(newTag, tag[subjIdx[3]:]...)
			return newTag
		}
		// No subject attribute at all — inject one right after "<file".
		const anchor = "<file"
		idx := bytes.Index(tag, []byte(anchor)) + len(anchor)
		newTag := make([]byte, 0, len(tag)+len(poster)+12)
		newTag = append(newTag, tag[:idx]...)
		newTag = append(newTag, ` subject="`...)
		newTag = append(newTag, poster...)
		newTag = append(newTag, '"')
		newTag = append(newTag, tag[idx:]...)
		return newTag
	})
	return out, fixed
}

// isRecoveryFile reports whether the given name (filename or NZB subject) refers to an
// optional recovery/parity volume that is not required to extract the main content.
func isRecoveryFile(names ...string) bool {
	for _, name := range names {
		if recoveryPattern.MatchString(strings.ToLower(strings.TrimSpace(name))) {
			return true
		}
	}
	return false
}

// requiresEncryptedRarVolume reports whether the file is a required volume in a
// password-protected RAR set. Encrypted archives cannot tolerate a ciphertext hole:
// without downloading and repairing the complete set, all later random-access
// offsets are unusable. Recovery volumes remain optional and are excluded here.
func requiresEncryptedRarVolume(meta map[string]string, names ...string) bool {
	if strings.TrimSpace(meta["password"]) == "" || isRecoveryFile(names...) {
		return false
	}
	for _, name := range names {
		if rarVolumeTokenPattern.MatchString(strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

// Parser handles NZB file parsing
type Parser struct {
	poolManager  pool.Manager  // Pool manager for dynamic pool access
	log          *slog.Logger  // Logger for debug/error messages
	deobfuscator *Deobfuscator // Filename deobfuscator

	// maxConcurrentFileParsers caps how many file parsers fetch yEnc headers in
	// parallel for a single title (0 = default). parserShareDivisor spreads them
	// across 1/N of the pool's free connections; <=1 disables the sharing
	// heuristic and uses the hard cap directly.
	maxConcurrentFileParsers int
	parserShareDivisor       int
}

// NewParser creates a new NZB parser
func NewParser(poolManager pool.Manager) *Parser {
	return &Parser{
		poolManager:              poolManager,
		log:                      slog.Default().With("component", "nzb-parser"),
		deobfuscator:             NewDeobfuscator(poolManager),
		maxConcurrentFileParsers: defaultMaxConcurrentNZBFileParsers,
		parserShareDivisor:       defaultParserShareDivisor,
	}
}

// SetConcurrency configures the per-title yEnc header-fetch parallelism.
// hardCap bounds how many file parsers run concurrently (0 leaves the default);
// shareDivisor spreads them across 1/N of the pool's free connections (<=1
// disables spreading and uses the hard cap alone).
func (p *Parser) SetConcurrency(hardCap, shareDivisor int) {
	if hardCap > 0 {
		p.maxConcurrentFileParsers = hardCap
	}
	if shareDivisor >= 0 {
		p.parserShareDivisor = shareDivisor
	}
}

// ParseFileWithContext parses an NZB file from a reader with context support for cancellation
func (p *Parser) ParseFileWithContext(ctx context.Context, r io.Reader, nzbPath string) (*ParsedNzb, error) {
	// Check for context cancellation before starting
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, NewNonRetryableError("failed to read NZB", err)
	}
	// Repair malformed NZBs that carry filenames in the poster attribute with an empty
	// subject; left unfixed, nzbparser collapses all such files into one unusable blob.
	if normalized, repaired := normalizeNzbSubjects(raw); repaired > 0 {
		p.log.Info("repaired malformed NZB: copied poster attribute into empty subject",
			"files_repaired", repaired)
		raw = normalized
	}

	n, err := nzbparser.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, NewNonRetryableError("failed to parse NZB XML", err)
	}

	if len(n.Files) == 0 {
		return nil, NewNonRetryableError("NZB file contains no files", nil)
	}

	parsed := &ParsedNzb{
		Path:     nzbPath,
		Filename: filepath.Base(nzbPath),
		Files:    make([]ParsedFile, 0, len(n.Files)),
	}
	// Determine segment size from meta chunk_size or fallback to first segment size
	var segSize int64
	if n.Meta != nil {
		if v, ok := n.Meta["chunk_size"]; ok {
			if iv, err := strconv.ParseInt(v, 10, 64); err == nil && iv > 0 {
				segSize = iv
			}
		}
	}

	// Process each file in the NZB in parallel
	// Filter out PAR2 files first, but retain their identity for completeness checks.
	var validFiles []nzbparser.NzbFile
	for _, file := range n.Files {
		if par2Pattern.MatchString(file.Filename) {
			parsed.Par2Files = append(parsed.Par2Files, par2IdentityFile(file))
			continue
		}
		validFiles = append(validFiles, file)
	}

	if len(validFiles) == 0 {
		return nil, NewNonRetryableError("NZB file contains no valid files (only PAR2)", nil)
	}

	// Check for context cancellation before parallel processing
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	// Each file parser opens NNTP body readers to inspect the first and final
	// yEnc headers. The width is a fraction of the pool's free connections
	// (bounded by the configured hard cap) so several concurrent resolves share
	// the pool; the pool itself backpressures the actual connection usage, so
	// this width only limits how many header round-trips run in parallel.
	// One unreadable volume rejects the release, unless it holds other archives.
	guard := newArchiveGuard(validFiles)
	parsedFiles, err := runBoundedFileParsers(ctx, len(validFiles), p.fileParserLimit(), func(parseCtx context.Context, i int) (*ParsedFile, error) {
		file := validFiles[i]
		if volume := guard.skip(i); volume != nil {
			return volume, nil
		}
		parsedFile, parseErr := p.parseFileWithContext(parseCtx, file, n.Meta, n.Files, parsed.Filename)
		if parseErr != nil {
			parseErr = fmt.Errorf("failed to parse file %s: %w", file.Subject, parseErr)
			if parseCtx.Err() == nil {
				if volume := guard.recover(i, parseErr); volume != nil {
					p.log.Warn("leaving out an archive with an unreadable volume", "filename", file.Filename, "error", parseErr)
					return volume, nil
				}
			}
			return nil, parseErr
		}
		return parsedFile, nil
	})
	if err != nil {
		return nil, err
	}

	// Aggregate results in the original order
	for _, parsedFile := range parsedFiles {
		parsed.Files = append(parsed.Files, *parsedFile)
		parsed.TotalSize += parsedFile.Size
		parsed.SegmentsCount += len(parsedFile.Segments)

		if len(parsedFile.Segments) > 0 {
			// Find the corresponding original file to check segment bytes
			for _, file := range validFiles {
				if file.Subject == parsedFile.Subject {
					if len(file.Segments) > 0 && file.Segments[0].Bytes > int(segSize) {
						// Fallback to the first segment size encountered
						segSize = int64(file.Segments[0].Bytes)
					}
					break
				}
			}
		}
	}

	parsed.SegmentSize = segSize

	// Determine NZB type based on content analysis
	parsed.Type = p.determineNzbType(parsed.Files)

	return parsed, nil
}

// fileParserLimit computes how many file parsers may run concurrently for a
// single title. It takes the configured hard cap, then — when the pool-sharing
// heuristic is enabled — narrows it so that the resulting in-flight yEnc header
// fetches never exceed 1/N of the pool's currently-free connections (each file
// parser can run first+last fetches in parallel, so the fetch budget is divided
// by parallelYEncFetchesPerParser). Several concurrent resolves can therefore
// each parallelize without one saturating the pool, and a constrained pool keeps
// the same in-flight fetch footprint as the historical fixed width. It always
// returns at least minConcurrentNZBFileParsers, even if the configured cap is
// lower, so a resolve never regresses below the historical fixed width.
func (p *Parser) fileParserLimit() int {
	limit := p.maxConcurrentFileParsers
	if limit <= 0 {
		limit = defaultMaxConcurrentNZBFileParsers
	}
	if p.parserShareDivisor > 1 && p.poolManager != nil {
		// Share 1/N of the connections that are free right now, expressed as an
		// in-flight header fetch budget, then convert back to file parsers. A 0
		// budget (pool saturated or absent) leaves the floor to apply below
		// rather than using the full cap against a busy pool.
		fetchBudget := p.poolManager.AvailableConnections() / p.parserShareDivisor
		if share := (fetchBudget + parallelYEncFetchesPerParser - 1) / parallelYEncFetchesPerParser; share < limit {
			limit = share
		}
	}
	if limit < minConcurrentNZBFileParsers {
		limit = minConcurrentNZBFileParsers
	}
	return limit
}

// runBoundedFileParsers preserves file order while canceling sibling probes as
// soon as one volume proves the release cannot be parsed. This prevents a bad
// multi-volume NZB from serially probing every remaining volume.
func runBoundedFileParsers(ctx context.Context, count, limit int, parse func(context.Context, int) (*ParsedFile, error)) ([]*ParsedFile, error) {
	group, parseCtx := errgroup.WithContext(ctx)
	group.SetLimit(limit)
	results := make([]*ParsedFile, count)

	for i := 0; i < count; i++ {
		if err := parseCtx.Err(); err != nil {
			break
		}
		i := i
		group.Go(func() error {
			parsedFile, err := parse(parseCtx, i)
			if err != nil {
				return err
			}
			results[i] = parsedFile
			return nil
		})
	}

	if err := group.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}
