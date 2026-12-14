package handlers

import (
	"context"
	"fmt"
)

// nextKeyframeAt is nextKeyframe that also returns where the keyframe's PES
// starts in the file.
func (s *tsScanner) nextKeyframeAt(ctx context.Context, offset, maxBytes int64) (pts int64, found bool, at, end int64, err error) {
	var (
		pending  bool
		curPTS   int64
		curAt    int64
		es       []byte
		foundPTS int64 = -1
		foundAt  int64
	)
	decide := func(complete bool) {
		if !pending {
			return
		}
		key, decided := tsClassifyAccessUnit(s.codec, es, complete || len(es) >= tsMaxPESProbe)
		if decided {
			pending = false
			if key {
				foundPTS, foundAt = curPTS, curAt
			}
		}
	}
	end, err = s.walk(ctx, offset, maxBytes, func(pkt mpegtsPacket, pktAt int64) bool {
		if pkt.pid != s.videoPID {
			return false
		}
		if pkt.pusi {
			decide(true)
			if foundPTS >= 0 {
				return true
			}
			pending = false
			p, esStart, ok := tsPESPTS(pkt.payload)
			if !ok {
				return false
			}
			if s.codec == tsCodecOther {
				// No slice parser for this codec: trust the random access
				// indicator. H.264/HEVC are checked on the slice itself, as
				// some muxers set the indicator on every PES.
				if pkt.rai {
					foundPTS, foundAt = p, pktAt
					return true
				}
				return false
			}
			curPTS, curAt, pending, es = p, pktAt, true, append(es[:0], pkt.payload[esStart:]...)
		} else if pending && len(es) < tsMaxPESProbe {
			es = append(es, pkt.payload...)
		}
		decide(false)
		return foundPTS >= 0
	})
	if err != nil {
		return 0, false, 0, end, err
	}
	if foundPTS >= 0 {
		return foundPTS, true, foundAt, end, nil
	}
	return 0, false, 0, end, nil
}

// mpegtsKeyframes samples video keyframe times (seconds, on the PTS clock)
// from a transport stream of the given duration.
func mpegtsKeyframes(ctx context.Context, src rangeSource, duration float64) ([]float64, error) {
	return mpegtsKeyframesForPID(ctx, src, duration, 0)
}

// mpegtsKeyframesForPID is mpegtsKeyframes for the video stream with the
// given PID (0: the first video stream).
func mpegtsKeyframesForPID(ctx context.Context, src rangeSource, duration float64, videoPID int) ([]float64, error) {
	head, err := src.ReadRange(ctx, 0, 64*1024)
	if err != nil {
		return nil, err
	}
	pktSize, off, ok := tsPacketLayout(head)
	if !ok {
		return nil, fmt.Errorf("%w: not an MPEG-TS file", errNoKeyframeIndex)
	}
	syncOff := int64(off)
	if pktSize == 192 {
		syncOff -= 4 // a packet starts at its 4-byte timecode
		if syncOff < 0 {
			syncOff += 192
		}
	}
	size := src.Size()
	if size <= 0 {
		return nil, fmt.Errorf("%w: unknown file size", errNoKeyframeIndex)
	}
	if duration <= 0 {
		return nil, fmt.Errorf("%w: unknown duration", errNoKeyframeIndex)
	}
	s := &tsScanner{src: src, pktSize: pktSize, syncOff: syncOff}
	if err := s.findVideoPID(ctx, videoPID); err != nil {
		return nil, err
	}

	probes := int(duration / stableCopyTargetSegment)
	if probes < 1 {
		probes = 1
	}
	if probes > tsMaxProbes {
		probes = tsMaxProbes
	}
	step := size / int64(probes)
	bytesPerSecond := float64(size) / duration
	maxScan := int64(bytesPerSecond * 12)
	if maxScan < tsMinGOPScan {
		maxScan = tsMinGOPScan
	}
	if maxScan > tsMaxGOPScan {
		maxScan = tsMaxGOPScan
	}

	var times []float64
	lastPTS, wraps := int64(-1), int64(0)
	next := int64(0)
	for i := 0; i < probes; i++ {
		at := int64(i) * step
		if at < next {
			at = next
		}
		if at >= size {
			break
		}
		pts, found, end, err := s.nextKeyframe(ctx, at, maxScan)
		if err != nil {
			return nil, err
		}
		next = end
		if !found {
			if end <= at {
				break // end of file
			}
			continue
		}
		// Unwrap the 33-bit clock (≈26.5h) against the previous keyframe, so
		// any number of wraps is followed.
		if lastPTS >= 0 {
			pts += wraps * tsPTSWrap
			if pts < lastPTS-tsPTSWrap/2 {
				wraps++
				pts += tsPTSWrap
			}
		}
		lastPTS = pts
		times = append(times, float64(pts)/tsPTSHz)
	}
	if len(times) == 0 {
		return nil, fmt.Errorf("%w: no video keyframes found", errNoKeyframeIndex)
	}
	return times, nil
}
