package streaming

import (
	"fmt"
	"strconv"
	"strings"
)

// ParseRangeHeader resolves a single-range "bytes=" Range header against a
// resource of the given size, returning the inclusive start and end offsets.
// Multi-range requests and other units are rejected.
func ParseRangeHeader(header string, size int64) (int64, int64, error) {
	if size <= 0 {
		return 0, 0, fmt.Errorf("invalid size")
	}
	value := strings.TrimSpace(header)
	if !strings.HasPrefix(strings.ToLower(value), "bytes=") {
		return 0, 0, fmt.Errorf("unsupported range unit")
	}

	spec := strings.TrimSpace(value[6:])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, fmt.Errorf("invalid range")
	}

	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range")
	}

	startStr := strings.TrimSpace(parts[0])
	endStr := strings.TrimSpace(parts[1])

	switch {
	case startStr == "":
		suffixLen, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffixLen <= 0 {
			return 0, 0, fmt.Errorf("invalid suffix range")
		}
		if suffixLen > size {
			suffixLen = size
		}
		return size - suffixLen, size - 1, nil
	case endStr == "":
		start, err := strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 || start >= size {
			return 0, 0, fmt.Errorf("invalid start range")
		}
		return start, size - 1, nil
	default:
		start, err := strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 {
			return 0, 0, fmt.Errorf("invalid start range")
		}
		end, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || end < start {
			return 0, 0, fmt.Errorf("invalid end range")
		}
		if start >= size {
			return 0, 0, fmt.Errorf("range out of bounds")
		}
		if end >= size {
			end = size - 1
		}
		return start, end, nil
	}
}
