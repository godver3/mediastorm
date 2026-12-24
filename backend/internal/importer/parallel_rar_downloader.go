package importer

import (
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/internal/usenet"
)

// parallelDbSegmentLoader implements the segment loader interface for database segments
type parallelDbSegmentLoader struct {
	segs []*metapb.SegmentData
}

func (dl parallelDbSegmentLoader) GetSegmentCount() int {
	return len(dl.segs)
}

func (dl parallelDbSegmentLoader) GetSegment(index int) (segment usenet.Segment, groups []string, ok bool) {
	if index < 0 || index >= len(dl.segs) {
		return usenet.Segment{}, nil, false
	}
	return usableSegment(dl.segs[index]), nil, true
}

// usableSegment describes the bytes of an article that belong to the file. The
// range builder reads Start..Size-1, so an article that is cut at its end, as at
// the volume borders of an outer archive, is given the size it is cut to.
func usableSegment(seg *metapb.SegmentData) usenet.Segment {
	size := seg.SegmentSize
	if seg.EndOffset >= seg.StartOffset && seg.EndOffset < size-1 {
		size = seg.EndOffset + 1
	}
	return usenet.Segment{Id: seg.Id, Start: seg.StartOffset, Size: size}
}
