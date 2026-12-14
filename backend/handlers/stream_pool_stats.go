package handlers

import (
	"strconv"
	"strings"
	"sync/atomic"
)

// parseRangeStart extracts the start byte from a Range header, including
// open-ended ranges like "bytes=12345-" that parseByteRange rejects.
func parseRangeStart(rangeHeader string) (int64, bool) {
	rangeHeader = strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return 0, false
	}
	spec := strings.TrimPrefix(rangeHeader, "bytes=")
	dash := strings.IndexByte(spec, '-')
	if dash < 0 {
		return 0, false
	}
	startStr := strings.TrimSpace(spec[:dash])
	if startStr == "" {
		return 0, false
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil {
		return 0, false
	}
	return start, true
}

// parseTotalSizeFromContentRange extracts the total file size from a
// Content-Range header like "bytes 0-999/5000".
func parseTotalSizeFromContentRange(cr string) int64 {
	cr = strings.TrimSpace(cr)
	if idx := strings.Index(cr, "/"); idx >= 0 {
		totalStr := strings.TrimSpace(cr[idx+1:])
		if totalStr != "*" {
			if total, err := strconv.ParseInt(totalStr, 10, 64); err == nil {
				return total
			}
		}
	}
	return 0
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// PoolStats holds a snapshot of stream pool memory and slot usage.
type PoolStats struct {
	TotalSlots    int
	ActiveSlots   int   // slots with active readers
	TotalBufferMB int64 // total buffer memory across all slots
}

// Stats returns a snapshot of the pool's current resource usage.
func (p *streamPool) Stats() PoolStats {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var stats PoolStats
	for _, slots := range p.files {
		for _, s := range slots {
			s.mu.Lock()
			stats.TotalSlots++
			stats.TotalBufferMB += int64(len(s.data))
			if atomic.LoadInt32(&s.readers) > 0 {
				stats.ActiveSlots++
			}
			s.mu.Unlock()
		}
	}
	stats.TotalBufferMB /= 1024 * 1024
	return stats
}

// parseContentRangeStart reports the first byte offset an upstream actually
// served, from a "bytes START-END/TOTAL" header. The pool must confirm this
// matches the window it asked for: filing a body that starts somewhere else
// under the requested offset corrupts every later read of that slot.
func parseContentRangeStart(value string) (int64, bool) {
	spec := strings.TrimSpace(value)
	if !strings.HasPrefix(strings.ToLower(spec), "bytes ") {
		return 0, false
	}
	spec = strings.TrimSpace(spec[len("bytes "):])
	if slash := strings.IndexByte(spec, '/'); slash >= 0 {
		spec = spec[:slash]
	}
	dash := strings.IndexByte(spec, '-')
	if dash <= 0 {
		return 0, false
	}
	start, err := strconv.ParseInt(strings.TrimSpace(spec[:dash]), 10, 64)
	if err != nil || start < 0 {
		return 0, false
	}
	return start, true
}
