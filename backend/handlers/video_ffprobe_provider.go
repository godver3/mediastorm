package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"novastream/internal/streamheaders"
	"novastream/services/streaming"
)

func (h *VideoHandler) runFFProbeFromProvider(ctx context.Context, cleanPath string) (*ffprobeOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Check if this is already an external URL (e.g., from AIOStreams pre-resolved streams)
	// If so, probe it directly without going through the provider
	if strings.HasPrefix(cleanPath, "http://") || strings.HasPrefix(cleanPath, "https://") {
		videoTracef("[video] ffprobe using external URL directly: %s", cleanPath)
		probeURL, requestHeaders := streamheaders.Extract(cleanPath)
		meta, err := h.runFFProbeWithHeaders(ctx, probeURL, nil, requestHeaders)
		if err != nil {
			return nil, fmt.Errorf("ffprobe external URL failed: %w", err)
		}
		return meta, nil
	}

	if h.streamer == nil {
		return nil, fmt.Errorf("stream provider not configured")
	}

	// Try to get a direct URL first - this allows ffprobe to seek for moov atom at end of file
	if directProvider, ok := h.streamer.(streaming.DirectURLProvider); ok {
		directURL, err := directProvider.GetDirectURL(ctx, cleanPath)
		if err == nil && directURL != "" {
			videoTracef("[video] ffprobe using direct URL for seekable access: %s", cleanPath)
			meta, err := h.runFFProbe(ctx, directURL, nil)
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				// Log but don't fail - fall through to WebDAV or piped approach
				log.Printf("[video] ffprobe with direct URL failed, trying alternatives: %v", err)
			} else {
				h.enrichBluRayStreamLanguages(ctx, cleanPath, meta)
				return meta, nil
			}
		} else if err != nil && errors.Is(err, streaming.ErrStaleTorrent) {
			return nil, fmt.Errorf("%w", streaming.ErrStaleTorrent)
		} else if err != nil && (ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, err
		} else if err != nil && !errors.Is(err, streaming.ErrNotFound) {
			log.Printf("[video] GetDirectURL failed for %q: %v", cleanPath, err)
		}
	}

	// Try WebDAV URL for usenet paths - allows ffprobe to seek
	if webdavURL := h.buildWebDAVURL(cleanPath); webdavURL != "" {
		videoTracef("[video] ffprobe using WebDAV URL for seekable access: %s", cleanPath)
		meta, err := h.runFFProbe(ctx, webdavURL, nil)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			// Log but don't fail - fall through to piped approach
			log.Printf("[video] ffprobe with WebDAV URL failed, falling back to piped probe: %v", err)
		} else {
			h.enrichBluRayStreamLanguages(ctx, cleanPath, meta)
			return meta, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Fall back to a ranged sample. Progressive MP4s often store moov after
	// mdat; piping only the first N bytes then reports "moov atom not found"
	// and can poison metadata with a truncated Format.Size. Detect that case
	// and probe ftyp+moov via ranged reads while playback stays a direct proxy.
	videoTracef("[video] ffprobe falling back to ranged sample probe for: %s", cleanPath)
	request := streaming.Request{Path: cleanPath, Method: http.MethodGet}
	if providerProbeSampleBytes > 0 {
		request.RangeHeader = fmt.Sprintf("bytes=0-%d", providerProbeSampleBytes-1)
	}

	resp, err := h.streamer.Stream(ctx, request)
	if err != nil {
		return nil, err
	}
	if resp.Body == nil {
		resp.Close()
		return nil, fmt.Errorf("provider ffprobe stream returned empty body")
	}

	totalSize := providerResponseTotalSize(resp)
	if totalSize <= 0 {
		if cr := resp.Headers.Get("Content-Range"); cr != "" {
			totalSize = parseContentRangeTotal(cr)
		}
	}
	// Cap sample read so a misbehaving provider cannot fill memory.
	limit := providerProbeSampleBytes
	if limit <= 0 {
		limit = 16 * 1024 * 1024
	}
	sample, readErr := readProviderProbeSample(ctx, resp, limit)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, readErr
	}
	if len(sample) == 0 {
		return nil, fmt.Errorf("provider ffprobe stream returned empty body")
	}

	if moovOff, ok := mp4MoovAtEndOffset(sample, totalSize); ok {
		meta, err := h.runFFProbeProviderMoovAtEnd(ctx, cleanPath, sample, moovOff, totalSize)
		if err != nil {
			log.Printf("[video] moov-at-end probe failed for %q: %v; trying piped sample", cleanPath, err)
		} else {
			h.enrichBluRayStreamLanguages(ctx, cleanPath, meta)
			return meta, nil
		}
	} else if totalSize > int64(len(sample)) {
		// Sample may be too short to see the full mdat header; still try a
		// tail-based moov lookup when the object is larger than the sample.
		if meta, err := h.runFFProbeProviderMoovAtEnd(ctx, cleanPath, sample, 0, totalSize); err == nil && meta != nil {
			h.enrichBluRayStreamLanguages(ctx, cleanPath, meta)
			return meta, nil
		}
	}

	pr, pw := io.Pipe()
	go func() {
		_, writeErr := pw.Write(sample)
		if writeErr != nil {
			pw.CloseWithError(writeErr)
			return
		}
		pw.Close()
	}()

	meta, err := h.runFFProbe(ctx, "pipe:0", pr)
	if err != nil {
		// Final attempt: moov may sit at EOF even when the prefix parser missed it
		// (e.g. 64-bit mdat size not fully present in the sample).
		if totalSize > int64(len(sample)) {
			if moovMeta, moovErr := h.runFFProbeProviderMoovAtEnd(ctx, cleanPath, sample, 0, totalSize); moovErr == nil && moovMeta != nil {
				h.enrichBluRayStreamLanguages(ctx, cleanPath, moovMeta)
				return moovMeta, nil
			}
		}
		return nil, err
	}
	// Piped sample size is not the media size; restore real length when known.
	if totalSize > 0 && meta != nil {
		if sz := parseInt64(meta.Format.Size); sz <= 0 || sz == int64(len(sample)) || sz < totalSize/2 {
			meta.Format.Size = strconv.FormatInt(totalSize, 10)
		}
	}
	h.enrichBluRayStreamLanguages(ctx, cleanPath, meta)
	return meta, nil
}

type providerProbeReadResult struct {
	data []byte
	err  error
}

func readProviderProbeSample(ctx context.Context, resp *streaming.Response, limit int64) ([]byte, error) {
	resultCh := make(chan providerProbeReadResult, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
		resultCh <- providerProbeReadResult{data: data, err: err}
	}()

	select {
	case result := <-resultCh:
		_ = resp.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return result.data, result.err
	case <-ctx.Done():
		// Some virtual Usenet files hold their read mutex while waiting for an
		// NNTP segment, so Close can itself block behind the read. Detach cleanup
		// and let cancellation release the probe caller immediately.
		go func() { _ = resp.Close() }()
		return nil, ctx.Err()
	}
}

const maxCLPIBytes = 1024 * 1024

func bluRayCLPIPath(sourcePath string) (string, bool) {
	matches := debridFilePathPattern.FindStringSubmatch(strings.TrimSpace(sourcePath))
	if len(matches) != 2 {
		return "", false
	}

	relativePath := filepath.ToSlash(matches[1])
	streamMatches := bluRayStreamPathPattern.FindStringSubmatch(relativePath)
	if len(streamMatches) != 3 {
		return "", false
	}

	return streamMatches[1] + "CLIPINF/" + streamMatches[2] + ".clpi", true
}

func parseCLPIStreamLanguages(data []byte) map[int]string {
	languages := make(map[int]string)
	for i := 0; i+6 < len(data); i++ {
		pid := int(data[i])<<8 | int(data[i+1])
		codingInfoLength := int(data[i+2])
		codingType := data[i+3]

		languageOffset := -1
		switch {
		case pid >= 0x1200 && pid <= 0x12ff && codingType == 0x90 && codingInfoLength >= 4:
			languageOffset = i + 4 // Presentation Graphics stream
		case pid >= 0x1100 && pid <= 0x11ff && codingType >= 0x80 && codingType <= 0x86 && codingInfoLength >= 5:
			languageOffset = i + 5 // Audio format/rate byte precedes language
		}
		if languageOffset < 0 || languageOffset+3 > len(data) {
			continue
		}

		languageBytes := data[languageOffset : languageOffset+3]
		valid := true
		for _, value := range languageBytes {
			if value < 'a' || value > 'z' {
				valid = false
				break
			}
		}
		if valid {
			languages[pid] = string(languageBytes)
		}
	}
	return languages
}

func parseFFProbeStreamPID(value string) (int, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0, false
	}
	pid, err := strconv.ParseInt(trimmed, 0, 32)
	if err != nil || pid < 0 || pid > 0xffff {
		return 0, false
	}
	return int(pid), true
}

func (h *VideoHandler) enrichBluRayStreamLanguages(ctx context.Context, sourcePath string, meta *ffprobeOutput) {
	if meta == nil || h.streamer == nil {
		return
	}

	needsLanguages := false
	for i := range meta.Streams {
		stream := &meta.Streams[i]
		codecType := strings.ToLower(strings.TrimSpace(stream.CodecType))
		if (codecType == "subtitle" || codecType == "audio") && normalizeTag(stream.Tags, "language") == "" {
			if _, ok := parseFFProbeStreamPID(stream.ID); ok {
				needsLanguages = true
				break
			}
		}
	}
	if !needsLanguages {
		return
	}

	clpiPath, ok := bluRayCLPIPath(sourcePath)
	if !ok {
		return
	}
	relatedProvider, ok := h.streamer.(streaming.RelatedFileProvider)
	if !ok {
		return
	}

	resp, err := relatedProvider.StreamRelatedFile(ctx, sourcePath, clpiPath)
	if err != nil {
		if !errors.Is(err, streaming.ErrNotFound) && !errors.Is(err, context.Canceled) {
			videoTracef("[video] CLPI lookup failed for %q: %v", sourcePath, err)
		}
		return
	}
	if resp == nil || resp.Body == nil {
		if resp != nil {
			_ = resp.Close()
		}
		return
	}
	defer resp.Close()
	if resp.ContentLength > maxCLPIBytes {
		videoTracef("[video] ignoring oversized CLPI companion for %q: %d bytes", sourcePath, resp.ContentLength)
		return
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCLPIBytes+1))
	if err != nil || len(data) > maxCLPIBytes {
		return
	}
	languages := parseCLPIStreamLanguages(data)
	if len(languages) == 0 {
		return
	}

	enriched := 0
	for i := range meta.Streams {
		stream := &meta.Streams[i]
		if normalizeTag(stream.Tags, "language") != "" {
			continue
		}
		pid, ok := parseFFProbeStreamPID(stream.ID)
		if !ok {
			continue
		}
		language, ok := languages[pid]
		if !ok {
			continue
		}
		if stream.Tags == nil {
			stream.Tags = make(map[string]string)
		}
		stream.Tags["language"] = language
		enriched++
	}
	if enriched > 0 {
		log.Printf("[video] enriched %d Blu-ray stream language(s) from %s", enriched, clpiPath)
	}
}
