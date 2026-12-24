package importer

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/javi11/nzbparser"
	"novastream/internal/encryption"
	"novastream/internal/encryption/rclone"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/usenetpool"
)

// parseFileWithContext processes a single file entry from the NZB with context support
func (p *Parser) parseFileWithContext(ctx context.Context, file nzbparser.NzbFile, meta map[string]string, allFiles []nzbparser.NzbFile, nzbFilename string) (*ParsedFile, error) {
	// Check for context cancellation before starting
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	sort.Sort(file.Segments)

	// Recovery/parity volumes (.par2, .rev) are optional repair data, not playable
	// content. Their articles are often the first to be DMCA'd or to fall out of
	// retention, so we must tolerate yEnc-header fetch failures on them and fall back
	// to the NZB-declared segment sizes rather than aborting the entire import.
	isRecovery := isRecoveryFile(file.Filename, file.Subject)

	// Fetch yEnc headers from the first segment to get correct filename and file size,
	// some nzbs have wrong filename in the segments. The first and (when sizing
	// normalization is needed) last segment headers are independent round-trips, so
	// they are fetched concurrently to halve this file's serialized header-fetch
	// wall-clock. firstPartSize is reused by normalizeSegmentSizesWithYenc so that
	// normalization need not re-fetch segment 0.
	var (
		yencFilename  string
		yencFileSize  int64
		firstPartSize int64
		lastPartSize  int64
		lastPartErr   error
		unnamed       bool
	)
	usePool := p.poolManager != nil && p.poolManager.HasPool()
	// needLast is true exactly when normalization will run, i.e. there are enough
	// segments and this is not an optional recovery/parity volume.
	needLast := usePool && len(file.Segments) >= 2 && !isRecovery
	if usePool && len(file.Segments) > 0 {
		// Check for context cancellation before network call
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		var (
			firstPartHeaders usenetpool.YencHeaders
			firstErr         error
			wg               sync.WaitGroup
		)
		if needLast {
			wg.Add(1)
			go func() {
				defer wg.Done()
				lastPartSize, lastPartErr = p.lastSegmentPartSize(ctx, file.Segments)
			}()
		}
		firstPartHeaders, firstErr = p.fetchYencHeaders(ctx, file.Segments[0], nil)

		if firstErr != nil {
			// Terminal first-segment verdicts fail fast: the concurrent last-segment
			// fetch is left to be cancelled by parseCtx when this file parser returns
			// an error, so a dead volume is not held up waiting on its sibling probe.
			if requiresEncryptedRarVolume(meta, file.Filename, file.Subject) {
				p.log.Warn("required encrypted RAR volume is unavailable",
					"filename", file.Filename, "error", firstErr)
				return nil, NewNonRetryableError(
					fmt.Sprintf("required encrypted RAR volume %s is incomplete", file.Filename), firstErr)
			}
			// A file of one article that holds no yEnc data is a text posted as
			// such, for example an .nfo: no reason to give up on the release.
			isText := len(file.Segments) == 1 && errors.Is(firstErr, usenetpool.ErrArticleEmpty)
			if IsArticleUnavailable(firstErr) && !isRecovery && !isText {
				p.log.Warn("required content article is unavailable; rejecting NZB",
					"filename", file.Filename, "error", firstErr)
				return nil, NewNonRetryableError(
					fmt.Sprintf("required content article for %s is unavailable", file.Filename), firstErr)
			}
			// A transiently missing first article must not abort the import: the
			// filename comes from the (now-repaired) subject and the uniform body
			// size is recovered from another segment during normalization below.
			wg.Wait()
			unnamed = !isRecovery && !isArticleGone(firstErr)
			p.log.Warn("first segment yEnc header unavailable; will recover sizing from other segments",
				"filename", file.Filename, "recovery", isRecovery, "error", firstErr)
		} else {
			wg.Wait()
			yencFilename = firstPartHeaders.FileName
			yencFileSize = int64(firstPartHeaders.FileSize)
			firstPartSize = int64(firstPartHeaders.PartSize)
		}
	}

	// Normalize segment sizes using yEnc PartSize headers if needed
	// This handles cases where NZB segment sizes include yEnc encoding overhead
	// This is required for all file types including RAR/7z since archive analysis
	// depends on accurate segment sizes for seeking within files
	if needLast {
		// Check for context cancellation before network call
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		// Reuse the already-fetched segment-0 PartSize and final-segment PartSize
		// (both resolved in parallel above); normalization recovers the uniform body
		// size from other segments when the first fetch was unavailable.
		err := p.normalizeSegmentSizesWithYenc(ctx, file.Segments, firstPartSize, lastPartSize, lastPartErr)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			// Normalization only errors when the uniform body part size could not be
			// resolved from ANY sampled segment — i.e. a genuinely damaged volume, not
			// a single transiently-missing article. Falling back to the overhead-laden
			// declared sizes would misalign every offset in this file, so abort it.
			p.log.Warn("could not normalize segment sizes; volume appears damaged",
				"error", err, "segments", len(file.Segments), "filename", file.Filename)
			return nil, NewNonRetryableError("failed to resolve yEnc segment sizes", err)
		}
	}

	// Convert segments
	segments := make([]*metapb.SegmentData, len(file.Segments))

	for i, seg := range file.Segments {
		segments[i] = &metapb.SegmentData{
			Id:          seg.ID,
			StartOffset: int64(0),
			EndOffset:   int64(seg.Bytes - 1),
			SegmentSize: int64(seg.Bytes),
		}
	}

	// Use yEnc file size if available, otherwise calculate using the sophisticated logic
	var totalSize int64
	if yencFileSize > 0 {
		totalSize = yencFileSize
	} else {
		var err error
		totalSize, err = p.calculateFileSize(file)
		if err != nil {
			// If we can't get the actual size, fallback to segment sum
			totalSize = p.calculateSegmentSum(file)
		}
	}

	var (
		password string
		salt     string
	)
	if meta != nil {
		if pwd, ok := meta["password"]; ok && pwd != "" {
			password = pwd
		}
		if s, ok := meta["salt"]; ok && s != "" {
			salt = s
		}
	}

	// Extract filename - priority: yEnc headers > meta file_name > file.Filename
	enc := metapb.Encryption_NONE // Default to no encryption

	// Start with yEnc filename if available, otherwise use NZB filename
	filename := yencFilename
	if filename == "" || IsProbablyObfuscated(filename) {
		filename = file.Filename
	}

	// Check metadata for overrides
	if meta != nil {
		if metaFilename, ok := meta["file_name"]; ok && metaFilename != "" {
			if _, ok := meta["file_size"]; ok {
				// This is a usenet-drive nzb with one file
				metaFilename = strings.TrimSuffix(nzbFilename, filepath.Ext(nzbFilename))
			}

			// This will add support for rclone encrypted files
			if strings.HasSuffix(strings.ToLower(metaFilename), rclone.EncFileExtension) {
				filename = metaFilename[:len(metaFilename)-4]
				enc = metapb.Encryption_RCLONE

				decSize, err := rclone.DecryptedSize(totalSize)
				if err != nil {
					return nil, NewNonRetryableError("failed to get decrypted size", err)
				}

				totalSize = decSize
			} else {
				filename = metaFilename
			}
		}

		if metaCipher, ok := meta["cipher"]; ok && metaCipher != "" {
			if metaCipher == string(encryption.RCloneCipherType) {
				enc = metapb.Encryption_RCLONE
			}
		}
	}

	// Attempt deobfuscation if filename appears obfuscated
	if IsProbablyObfuscated(filename) {
		p.log.Debug("Attempting deobfuscation", "filename", filename, "subject", file.Subject)

		// Attempt deobfuscation using all available files in the NZB
		if result := p.deobfuscator.DeobfuscateFilename(filename, allFiles, file); result.Success {
			filename = result.DeobfuscatedFilename
		} else {
			p.log.Warn("Unable to deobfuscate filename",
				"filename", filename,
				"subject", file.Subject)
		}
	}

	// Check if this is a RAR or 7z file
	isRarArchive := rarPattern.MatchString(filename)
	is7zArchive := sevenZipPattern.MatchString(filename)

	parsedFile := &ParsedFile{
		Subject:      file.Subject,
		Filename:     filename,
		Size:         totalSize,
		Segments:     segments,
		Groups:       file.Groups,
		IsRarArchive: isRarArchive,
		Is7zArchive:  is7zArchive,
		Encryption:   enc,
		Password:     password,
		Salt:         salt,
		unnamed:      unnamed,
	}

	return parsedFile, nil
}

// calculateFileSize implements the sophisticated size calculation logic
func (p *Parser) calculateFileSize(file nzbparser.NzbFile) (int64, error) {
	// Priority 3: Different segment sizes - fetch yenc header to get actual file size
	if p.poolManager != nil && p.poolManager.HasPool() {
		if actualSize, err := p.fetchActualFileSizeFromYencHeader(file); err == nil {
			return actualSize, nil
		}
	}

	// Fallback: use segment sum if yenc header fetch failed
	return p.calculateSegmentSum(file), nil
}

// calculateSegmentSum calculates the total size by summing all segment sizes
func (p *Parser) calculateSegmentSum(file nzbparser.NzbFile) int64 {
	var segmentSum int64
	for _, seg := range file.Segments {
		segmentSum += int64(seg.Bytes)
	}
	return segmentSum
}

// fetchActualFileSizeFromYencHeader fetches the yenc header to get the actual file size
func (p *Parser) fetchActualFileSizeFromYencHeader(file nzbparser.NzbFile) (int64, error) {
	if p.poolManager == nil {
		return 0, NewNonRetryableError("no pool manager available", nil)
	}

	cp, err := p.poolManager.GetPool()
	if err != nil {
		return 0, NewNonRetryableError("no connection pool available", err)
	}

	if len(file.Segments) == 0 {
		return 0, fmt.Errorf("no segments available")
	}

	// Use first segment to get yenc headers
	firstSegment := file.Segments[0]

	// Create context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()

	// Get a connection from the pool
	r, err := cp.BodyReader(ctx, firstSegment.ID, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to get body reader: %w", err)
	}
	r = guardNNTPBodyReader(r)
	if r == nil {
		return 0, fmt.Errorf("pool returned a nil body reader for segment %s", firstSegment.ID)
	}
	defer r.Close()

	// Get yenc headers
	h, err := getYencHeadersWithContext(ctx, r)
	if err != nil {
		return 0, fmt.Errorf("failed to get yenc headers: %w", err)
	}

	if h.FileSize <= 0 {
		return 0, fmt.Errorf("invalid file size from yenc header: %d", h.FileSize)
	}

	return int64(h.FileSize), nil
}

// fetchYencPartSize fetches the yenc header to get the actual part size for a specific segment
func (p *Parser) fetchYencHeaders(ctx context.Context, segment nzbparser.NzbSegment, groups []string) (usenetpool.YencHeaders, error) {
	if p.poolManager == nil {
		return usenetpool.YencHeaders{}, NewNonRetryableError("no pool manager available", nil)
	}

	cp, err := p.poolManager.GetPool()
	if err != nil {
		return usenetpool.YencHeaders{}, NewNonRetryableError("no connection pool available", err)
	}

	var result usenetpool.YencHeaders
	err = retry.Do(
		func() error {
			// Create context with timeout for each retry attempt
			ctx, cancel := context.WithTimeout(ctx, time.Second*30)
			defer cancel()

			// Get a connection from the pool
			r, err := cp.BodyReader(ctx, segment.ID, groups)
			if err != nil {
				// Check if the error indicates the article is missing from all providers
				// This is a permanent error that shouldn't be retried
				errMsg := err.Error()
				if strings.Contains(errMsg, "not found in any") || strings.Contains(errMsg, "no such article") {
					return NewNonRetryableError("article not available", fmt.Errorf("%w: %w", ErrArticleUnavailable, err))
				}
				return fmt.Errorf("failed to get body reader: %w", err)
			}
			r = guardNNTPBodyReader(r)
			if r == nil {
				return fmt.Errorf("pool returned a nil body reader for segment %s", segment.ID)
			}
			defer r.Close()

			// Get yenc headers. A sibling file parser may cancel this context
			// while BodyReader is returning; some nntppool versions can then
			// return a non-nil wrapper whose inner reader is nil, so the helper
			// below checks cancellation before calling into it.
			h, err := getYencHeadersWithContext(ctx, r)
			if err != nil {
				if errors.Is(err, usenetpool.ErrNoYencHeaders) {
					// Not yEnc encoded: fetching it again will not change that.
					return NewNonRetryableError("article is not yEnc encoded", err)
				}
				return fmt.Errorf("failed to get yenc headers: %w", err)
			}

			result = h
			return nil
		},
		retry.Attempts(3),
		retry.Context(ctx),
		retry.Delay(1*time.Second),
		retry.DelayType(retry.BackOffDelay),
		retry.MaxDelay(5*time.Second),
		retry.RetryIf(func(err error) bool {
			// Don't retry if this is a non-retryable error
			return !IsNonRetryable(err)
		}),
		retry.OnRetry(func(n uint, err error) {
			p.log.Warn("Retrying fetchYencHeaders",
				"attempt", n+1,
				"segment_id", segment.ID,
				"error", err)
		}),
	)
	if err != nil {
		return usenetpool.YencHeaders{}, err
	}

	if result.PartSize <= 0 {
		return usenetpool.YencHeaders{}, fmt.Errorf("invalid part size from yenc header: %d", result.PartSize)
	}

	return result, nil
}

// getYencHeadersWithContext contains failures from the external NNTP reader at
// the importer boundary. In particular, nntppool may return a typed wrapper
// around a nil reader when BodyReader races with context cancellation. Calling
// GetYencHeaders on that wrapper panics instead of returning an error.
func getYencHeadersWithContext(ctx context.Context, reader usenetpool.ArticleBodyReader) (headers usenetpool.YencHeaders, err error) {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return usenetpool.YencHeaders{}, ctxErr
		}
	}
	if reader == nil {
		return usenetpool.YencHeaders{}, errors.New("NNTP body reader is nil")
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			headers = usenetpool.YencHeaders{}
			err = fmt.Errorf("NNTP body reader panicked while reading yEnc headers: %v", recovered)
		}
	}()

	return reader.GetYencHeaders()
}

// normalizeSegmentSizesWithYenc normalizes segment sizes using yEnc PartSize headers
// This handles cases where NZB segment sizes include yEnc overhead
// normalizeSegmentSizesWithYenc rewrites NZB segment byte counts to the actual
// yEnc part sizes. firstPartSize is the segment-0 PartSize already obtained by the
// caller; lastPartSize/lastPartErr are the final segment's PartSize (and any error)
// fetched concurrently by the caller. When firstPartSize is <= 0 we skip re-fetching
// segment 0 and only recover the uniform body size from another leading segment.
func (p *Parser) normalizeSegmentSizesWithYenc(ctx context.Context, segments []nzbparser.NzbSegment, firstPartSize, lastPartSize int64, lastPartErr error) error {
	if len(segments) < 2 {
		// Not enough segments to determine if normalization is needed
		return nil
	}

	// Resolve the uniform body part size. Every non-last segment shares this size,
	// so if the caller's segment-0 fetch was missing we can recover it from any other
	// leading segment — a single transiently-absent article must not defeat sizing.
	if firstPartSize <= 0 {
		var err error
		firstPartSize, err = p.fetchUniformPartSize(ctx, segments)
		if firstPartSize <= 0 {
			return fmt.Errorf("could not resolve uniform yEnc part size from any leading segment: %w", err)
		}
	}

	// A confirmed all-provider miss on the last segment makes the content
	// incomplete and is terminal; transient header failures keep the declared size.
	if lastPartErr != nil {
		if IsArticleUnavailable(lastPartErr) {
			return lastPartErr
		}
		p.log.Warn("last segment yEnc header unavailable; keeping declared size for final segment",
			"error", lastPartErr, "segments", len(segments))
	}

	applyNormalizedSizes(segments, firstPartSize, lastPartSize)
	return nil
}
