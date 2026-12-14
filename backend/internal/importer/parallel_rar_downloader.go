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
	seg := dl.segs[index]

	return usenet.Segment{
		Id:    seg.Id,
		Start: seg.StartOffset,
		Size:  seg.SegmentSize,
	}, nil, true
}
