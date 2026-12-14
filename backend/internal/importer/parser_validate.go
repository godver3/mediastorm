package importer

import (
	"context"
	"fmt"

	"github.com/javi11/nzbparser"
)

// lastSegmentPartSize fetches the yEnc PartSize of a file's final segment for
// normalization. It runs concurrently with the first-segment fetch so that both
// independent round-trips overlap, halving the per-file header-fetch wall-clock.
func (p *Parser) lastSegmentPartSize(ctx context.Context, segments []nzbparser.NzbSegment) (int64, error) {
	if len(segments) == 0 {
		return 0, nil
	}
	h, err := p.fetchYencHeaders(ctx, segments[len(segments)-1], nil)
	if err != nil {
		return 0, err
	}
	return int64(h.PartSize), nil
}

// fetchUniformPartSize resolves the yEnc part size shared by a file's uniform body
// segments, trying several leading segments so that a single transiently-missing
// article does not defeat size normalization. The last segment is never sampled
// because its size differs from the body. Returns 0 if none could be resolved.
func (p *Parser) fetchUniformPartSize(ctx context.Context, segments []nzbparser.NzbSegment) (int64, error) {
	maxTries := 5
	if limit := len(segments) - 1; maxTries > limit {
		maxTries = limit
	}
	var lastErr error
	for i := 0; i < maxTries; i++ {
		h, err := p.fetchYencHeaders(ctx, segments[i], nil)
		if err == nil && h.PartSize > 0 {
			return int64(h.PartSize), nil
		}
		if IsArticleUnavailable(err) {
			return 0, err
		}
		lastErr = err
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
	}
	return 0, lastErr
}

// applyNormalizedSizes overrides segment byte counts with the resolved yEnc part
// sizes: every segment except the last takes firstPartSize, the last takes
// lastPartSize. A non-positive size is left untouched so a missing header never
// zeroes out a segment.
func applyNormalizedSizes(segments []nzbparser.NzbSegment, firstPartSize, lastPartSize int64) {
	if len(segments) < 2 {
		return
	}
	if firstPartSize > 0 {
		for i := 0; i < len(segments)-1; i++ {
			segments[i].Bytes = int(firstPartSize)
		}
	}
	if lastPartSize > 0 {
		segments[len(segments)-1].Bytes = int(lastPartSize)
	}
}

// determineNzbType analyzes the parsed files to determine the NZB type
func (p *Parser) determineNzbType(files []ParsedFile) NzbType {
	if len(files) == 1 {
		// Single file NZB
		if files[0].IsRarArchive {
			return NzbTypeRarArchive
		}
		if files[0].Is7zArchive {
			return NzbType7zArchive
		}
		return NzbTypeSingleFile
	}

	// Multiple files - check if any are RAR or 7z archives
	hasRarFiles := false
	has7zFiles := false
	for _, file := range files {
		if file.IsRarArchive {
			hasRarFiles = true
		}
		if file.Is7zArchive {
			has7zFiles = true
		}
	}

	if hasRarFiles {
		return NzbTypeRarArchive
	}

	if has7zFiles {
		return NzbType7zArchive
	}

	return NzbTypeMultiFile
}

// ValidateNzb performs basic validation on the parsed NZB
func (p *Parser) ValidateNzb(parsed *ParsedNzb) error {
	if parsed.TotalSize <= 0 {
		return NewNonRetryableError("invalid NZB: total size is zero", nil)
	}

	if parsed.SegmentsCount <= 0 {
		return NewNonRetryableError("invalid NZB: no segments found", nil)
	}

	for i, file := range parsed.Files {
		if len(file.Segments) == 0 {
			return NewNonRetryableError(fmt.Sprintf("invalid NZB: file %d has no segments", i), nil)
		}

		if file.Size <= 0 {
			return NewNonRetryableError(fmt.Sprintf("invalid NZB: file %d has invalid size", i), nil)
		}

		// Note: groups are optional — many indexers (Zyclops, NZBHydra) omit them.
		// Segment article IDs are globally unique, so groups aren't needed for downloading.
	}

	return nil
}
