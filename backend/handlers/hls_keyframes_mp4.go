package handlers

import (
	"context"
	"encoding/binary"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

func matroskaKeyframes(ctx context.Context, src rangeSource) ([]float64, error) {
	head, err := src.ReadRange(ctx, 0, 256*1024)
	if err != nil {
		return nil, err
	}
	el, ok := readEBMLElement(head, 0)
	if !ok || el.ID != ebmlIDHeader || el.Size < 0 {
		return nil, fmt.Errorf("%w: not a Matroska file", errNoKeyframeIndex)
	}
	if el.Size > int64(len(head)) {
		return nil, fmt.Errorf("%w: oversized EBML header", errNoKeyframeIndex)
	}
	seg, ok := readEBMLElement(head, el.DataOffset+int(el.Size))
	if !ok || seg.ID != mkvIDSegment {
		return nil, fmt.Errorf("%w: Matroska segment not found", errNoKeyframeIndex)
	}
	segmentStart := int64(seg.DataOffset)

	timecodeScale := uint64(1_000_000)
	videoTrack := uint64(0)
	var cuesPos int64 = -1
	var seekHeads []int64

	parseInfo := func(data []byte) {
		ebmlChildren(data, func(c ebmlElement, d []byte) {
			if c.ID == mkvIDTimecodeScale {
				if v := ebmlUint(d); v > 0 {
					timecodeScale = v
				}
			}
		})
	}
	parseTracks := func(data []byte) {
		ebmlChildren(data, func(c ebmlElement, d []byte) {
			if c.ID != mkvIDTrackEntry || videoTrack != 0 {
				return
			}
			var number, kind uint64
			ebmlChildren(d, func(t ebmlElement, td []byte) {
				switch t.ID {
				case mkvIDTrackNumber:
					number = ebmlUint(td)
				case mkvIDTrackType:
					kind = ebmlUint(td)
				}
			})
			if kind == 1 {
				videoTrack = number
			}
		})
	}
	positions := map[uint64]int64{}
	parseSeekHead := func(data []byte) {
		ebmlChildren(data, func(c ebmlElement, d []byte) {
			if c.ID != mkvIDSeek {
				return
			}
			var id uint64
			var pos int64 = -1
			ebmlChildren(d, func(s ebmlElement, sd []byte) {
				switch s.ID {
				case mkvIDSeekID:
					id = ebmlUint(sd)
				case mkvIDSeekPosition:
					pos = int64(ebmlUint(sd))
				}
			})
			if pos < 0 {
				return
			}
			if id == mkvIDSeekHead {
				seekHeads = append(seekHeads, segmentStart+pos)
			} else if _, seen := positions[id]; !seen {
				positions[id] = segmentStart + pos
			}
		})
	}

	// Walk the top-level children present in the first read.
	var cuesInline []byte
	for off := seg.DataOffset; off < len(head); {
		c, ok := readEBMLElement(head, off)
		if !ok || c.Size < 0 || c.ID == mkvIDCluster {
			break
		}
		if c.Size > int64(len(head)-c.DataOffset) {
			break
		}
		end := c.DataOffset + int(c.Size)
		data := head[c.DataOffset:end]
		switch c.ID {
		case mkvIDSeekHead:
			parseSeekHead(data)
		case mkvIDInfo:
			parseInfo(data)
		case mkvIDTracks:
			parseTracks(data)
		case mkvIDCues:
			cuesInline = data
		}
		off = end
	}

	// Elements that did not fit in the first read are fetched by position.
	fetchElement := func(pos int64) (ebmlElement, []byte, error) {
		hdr, err := src.ReadRange(ctx, pos, 16)
		if err != nil {
			return ebmlElement{}, nil, err
		}
		c, ok := readEBMLElement(hdr, 0)
		if !ok || c.Size < 0 || c.Size > stableCopyMaxIndexBytes {
			return ebmlElement{}, nil, fmt.Errorf("%w: bad element at %d", errNoKeyframeIndex, pos)
		}
		data, err := src.ReadRange(ctx, pos+int64(c.DataOffset), c.Size)
		if err != nil {
			return ebmlElement{}, nil, err
		}
		if int64(len(data)) != c.Size {
			return ebmlElement{}, nil, fmt.Errorf("%w: short read at %d", errNoKeyframeIndex, pos)
		}
		return c, data, nil
	}
	for i := 0; i < len(seekHeads) && i < 4; i++ {
		if c, data, err := fetchElement(seekHeads[i]); err == nil && c.ID == mkvIDSeekHead {
			parseSeekHead(data)
		}
	}
	if videoTrack == 0 {
		if pos, ok := positions[mkvIDTracks]; ok {
			if c, data, err := fetchElement(pos); err == nil && c.ID == mkvIDTracks {
				parseTracks(data)
			}
		}
	}
	if pos, ok := positions[mkvIDInfo]; ok && timecodeScale == 1_000_000 {
		if c, data, err := fetchElement(pos); err == nil && c.ID == mkvIDInfo {
			parseInfo(data)
		}
	}
	if videoTrack == 0 {
		return nil, fmt.Errorf("%w: no video track", errNoKeyframeIndex)
	}
	cues := cuesInline
	if cues == nil {
		if pos, ok := positions[mkvIDCues]; ok {
			cuesPos = pos
		}
		if cuesPos < 0 {
			return nil, fmt.Errorf("%w: Matroska file has no Cues", errNoKeyframeIndex)
		}
		c, data, err := fetchElement(cuesPos)
		if err != nil {
			return nil, err
		}
		if c.ID != mkvIDCues {
			return nil, fmt.Errorf("%w: SeekHead points at element %x, not Cues", errNoKeyframeIndex, c.ID)
		}
		cues = data
	}

	var times []float64
	ebmlChildren(cues, func(c ebmlElement, d []byte) {
		if c.ID != mkvIDCuePoint {
			return
		}
		var cueTime uint64
		hasTime, forVideo := false, false
		ebmlChildren(d, func(p ebmlElement, pd []byte) {
			switch p.ID {
			case mkvIDCueTime:
				cueTime, hasTime = ebmlUint(pd), true
			case mkvIDCueTrackPos:
				ebmlChildren(pd, func(t ebmlElement, td []byte) {
					if t.ID == mkvIDCueTrack && ebmlUint(td) == videoTrack {
						forVideo = true
					}
				})
			}
		})
		if hasTime && forVideo {
			times = append(times, float64(cueTime)*float64(timecodeScale)/1e9)
		}
	})
	if len(times) == 0 {
		return nil, fmt.Errorf("%w: Cues list no video keyframes", errNoKeyframeIndex)
	}
	return times, nil
}

// --- MP4 ----------------------------------------------------------------------

type mp4Box struct {
	Type string
	Data []byte
}

// mp4Children splits a box payload into child boxes.
func mp4Children(payload []byte) []mp4Box {
	var boxes []mp4Box
	for off := 0; off+8 <= len(payload); {
		size := int64(binary.BigEndian.Uint32(payload[off:]))
		typ := string(payload[off+4 : off+8])
		hdr := int64(8)
		if size == 1 {
			if off+16 > len(payload) {
				break
			}
			size = int64(binary.BigEndian.Uint64(payload[off+8:]))
			hdr = 16
		} else if size == 0 {
			size = int64(len(payload) - off)
		}
		if size < hdr || size > int64(len(payload)-off) {
			break
		}
		boxes = append(boxes, mp4Box{Type: typ, Data: payload[off+int(hdr) : off+int(size)]})
		off += int(size)
	}
	return boxes
}

func mp4Find(payload []byte, path ...string) []byte {
	cur := payload
	for _, want := range path {
		found := false
		for _, b := range mp4Children(cur) {
			if b.Type == want {
				cur, found = b.Data, true
				break
			}
		}
		if !found {
			return nil
		}
	}
	return cur
}

func mp4Keyframes(ctx context.Context, src rangeSource) ([]float64, error) {
	// Locate moov by walking top-level box headers.
	var moov []byte
	for off := int64(0); ; {
		hdr, err := src.ReadRange(ctx, off, 16)
		if err != nil || len(hdr) < 8 {
			break
		}
		size := int64(binary.BigEndian.Uint32(hdr))
		typ := string(hdr[4:8])
		hdrLen := int64(8)
		if size == 1 && len(hdr) >= 16 {
			size = int64(binary.BigEndian.Uint64(hdr[8:]))
			hdrLen = 16
		} else if size == 0 {
			if src.Size() <= 0 {
				break
			}
			size = src.Size() - off
		}
		if size < hdrLen {
			break
		}
		if typ == "moov" {
			if size > stableCopyMaxIndexBytes {
				return nil, fmt.Errorf("%w: moov too large", errNoKeyframeIndex)
			}
			moov, err = src.ReadRange(ctx, off+hdrLen, size-hdrLen)
			if err != nil {
				return nil, err
			}
			break
		}
		off += size
		if src.Size() > 0 && off >= src.Size() {
			break
		}
	}
	if moov == nil {
		return nil, fmt.Errorf("%w: moov box not found", errNoKeyframeIndex)
	}
	if mp4Find(moov, "mvex") != nil {
		return nil, fmt.Errorf("%w: fragmented MP4", errNoKeyframeIndex)
	}
	for _, trak := range mp4Children(moov) {
		if trak.Type != "trak" {
			continue
		}
		hdlr := mp4Find(trak.Data, "mdia", "hdlr")
		if len(hdlr) < 12 || string(hdlr[8:12]) != "vide" {
			continue
		}
		return mp4TrackKeyframes(trak.Data)
	}
	return nil, fmt.Errorf("%w: no video track", errNoKeyframeIndex)
}

func mp4TrackKeyframes(trak []byte) ([]float64, error) {
	mdhd := mp4Find(trak, "mdia", "mdhd")
	if len(mdhd) < 24 {
		return nil, fmt.Errorf("%w: bad mdhd", errNoKeyframeIndex)
	}
	var timescale uint32
	if mdhd[0] == 1 {
		if len(mdhd) < 32 {
			return nil, fmt.Errorf("%w: bad mdhd", errNoKeyframeIndex)
		}
		timescale = binary.BigEndian.Uint32(mdhd[20:])
	} else {
		timescale = binary.BigEndian.Uint32(mdhd[12:])
	}
	if timescale == 0 {
		return nil, fmt.Errorf("%w: zero timescale", errNoKeyframeIndex)
	}
	stbl := mp4Find(trak, "mdia", "minf", "stbl")
	stts := mp4Find(stbl, "stts")
	stss := mp4Find(stbl, "stss")
	if len(stts) < 8 || len(stss) < 8 {
		return nil, fmt.Errorf("%w: missing stts/stss", errNoKeyframeIndex)
	}
	// Sample tables are run-length encoded; walk them alongside the sorted
	// sync-sample list instead of expanding per-sample arrays (a hostile file
	// could claim billions of samples).
	sttsRuns := mp4Runs(stts, false)
	cttsRuns := mp4Runs(mp4Find(stbl, "ctts"), true)
	// Edit list: the first media time shown (B-frame delay compensation).
	var mediaStart int64
	if elst := mp4Find(trak, "edts", "elst"); len(elst) >= 8 {
		n := int(binary.BigEndian.Uint32(elst[4:]))
		pos := 8
		for i := 0; i < n; i++ {
			var mediaTime int64
			if elst[0] == 1 {
				if pos+20 > len(elst) {
					break
				}
				mediaTime = int64(binary.BigEndian.Uint64(elst[pos+8:]))
				pos += 20
			} else {
				if pos+12 > len(elst) {
					break
				}
				mediaTime = int64(int32(binary.BigEndian.Uint32(elst[pos+4:])))
				pos += 12
			}
			if mediaTime >= 0 { // -1 marks an empty edit
				mediaStart = mediaTime
				break
			}
		}
	}
	syncCount := int(binary.BigEndian.Uint32(stss[4:]))
	if available := (len(stss) - 8) / 4; syncCount > available {
		syncCount = available
	}
	sync := make([]int64, 0, syncCount)
	for i := 0; i < syncCount; i++ {
		if n := int64(binary.BigEndian.Uint32(stss[8+i*4:])) - 1; n >= 0 {
			sync = append(sync, n)
		}
	}
	sort.Slice(sync, func(i, j int) bool { return sync[i] < sync[j] })
	dtsCursor, ctsCursor := mp4RunCursor{runs: sttsRuns}, mp4RunCursor{runs: cttsRuns}
	times := make([]float64, 0, len(sync))
	for _, sample := range sync {
		dts, ok := dtsCursor.decodeTime(sample)
		if !ok {
			break
		}
		cts, _ := ctsCursor.value(sample)
		times = append(times, float64(dts+cts-mediaStart)/float64(timescale))
	}
	if len(times) == 0 {
		return nil, fmt.Errorf("%w: no sync samples", errNoKeyframeIndex)
	}
	return times, nil
}

// --- session helpers -----------------------------------------------------------

// usesStableCopyTimeline reports whether the session serves a keyframe-cut,
// video-copy stable timeline.
func (session *HLSSession) usesStableCopyTimeline() bool {
	return session != nil && session.StableCopy && len(session.copyStarts()) > 0
}

// usesStableTimeline covers both stable timelines (Cast transcode and copy):
// a full-length playlist whose segment N always maps to the same media time.
func (session *HLSSession) usesStableTimeline() bool {
	return session.usesStableCastTimeline() || session.usesStableCopyTimeline()
}

// stableCopySegmentStart returns the media start time of segment n.
func (session *HLSSession) stableCopySegmentStart(n int) (float64, bool) {
	starts := session.copyStarts()
	if n < 0 || n >= len(starts) {
		return 0, false
	}
	return starts[n], true
}

// stableCopySegmentIndex returns the segment containing media time t.
func (session *HLSSession) stableCopySegmentIndex(t float64) int {
	starts := session.copyStarts()
	i := sort.Search(len(starts), func(i int) bool { return starts[i] > t }) - 1
	if i < 0 {
		return 0
	}
	return i
}

// stableCopySegmentTimes lists the cut times FFmpeg needs for a run that
// starts at segment startNumber. How the segment muxer reads -segment_times
// depends on the FFmpeg version (see segmentTimesAbsolute): FFmpeg 5 compares
// them with the packet timestamps, which with -copyts are the timeline
// itself; FFmpeg 7 (the jellyfin-ffmpeg build mediastorm ships) measures them
// from the run's first packet, so they are relative to the run's first
// segment.
func stableCopySegmentTimes(starts []float64, startNumber int, absolute bool) string {
	if startNumber < 0 || startNumber >= len(starts) {
		return ""
	}
	base := starts[startNumber]
	if absolute {
		base = 0
	}
	parts := make([]string, 0, len(starts))
	for i := startNumber + 1; i < len(starts); i++ {
		parts = append(parts, strconv.FormatFloat(starts[i]-base, 'f', 3, 64))
	}
	return strings.Join(parts, ",")
}
