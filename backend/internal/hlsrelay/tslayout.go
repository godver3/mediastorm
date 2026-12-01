package hlsrelay

import "sync"

// FFmpeg's HLS demuxer keeps one MPEG-TS demuxer for a whole media playlist. Stitched-ad channels
// (Pluto TV) splice ads and bumpers whose segments carry the same codecs on other PIDs, in another
// order, with or without an ID3 stream. The demuxer then opens new streams that FFmpeg's output
// does not map (the output loses video or audio until a restart), and matching the new streams to
// the old by PMT position (merge_pmt_versions) crosses audio and video when the order flips.
//
// tsLayout rewrites a playlist's segments to one layout: its video on tsVideoPID, its audio on
// tsAudioPID, always declared in that order by a PAT and PMT of its own, everything else (ID3, a
// separate PCR PID) dropped, and continuity counters numbered on across segments. A segment with
// more than one video or audio stream (a multi-language channel) is left as it is.

const (
	tsPacketSize = 188
	tsPMTPID     = 0x1000
	tsVideoPID   = 0x100
	tsAudioPID   = 0x101
)

type tsKind int

const (
	tsOther tsKind = iota
	tsVideo
	tsAudio
)

func tsStreamKind(streamType byte) tsKind {
	switch streamType {
	case 0x01, 0x02, 0x10, 0x1b, 0x24, 0x42, 0xea:
		return tsVideo
	case 0x03, 0x04, 0x0f, 0x11, 0x81, 0x87:
		return tsAudio
	}
	return tsOther
}

// tsLayout is one media playlist's output layout. Once a kind has been seen it stays declared, so
// a segment without audio (or the first segments of a channel) does not make audio appear as a new
// stream later.
type tsLayout struct {
	mu         sync.Mutex
	videoType  byte // 0: not seen yet
	audioType  byte
	version    byte
	continuity map[uint16]byte
	// offsets are the shift (90 kHz ticks) of each anchored discontinuity group.
	offsets map[int]int64
}

func newTSLayout() *tsLayout {
	return &tsLayout{continuity: map[uint16]byte{}, offsets: map[int]int64{}}
}

// offsetFor is the shift of an anchored segment's group, set from its first segment seen.
func (l *tsLayout) offsetFor(anchor tsAnchor, segment []byte, pid uint16) int64 {
	if !anchor.ok {
		return 0
	}
	if offset, ok := l.offsets[anchor.group]; ok {
		return offset
	}
	first, _, ok := tsPTSRange(segment, pid)
	if !ok {
		return 0
	}
	if len(l.offsets) > 256 {
		clear(l.offsets)
	}
	offset := anchor.ticks - int64(first)
	l.offsets[anchor.group] = offset
	return offset
}

func shiftTimestamp(ts uint64, offset int64) uint64 {
	return uint64(int64(ts)+offset) & tsTimestampMask
}

// shiftPacketTimestamps moves a packet's PCR and, at a PES start, its PTS and DTS by offset.
func shiftPacketTimestamps(packet []byte, offset int64) {
	if offset == 0 {
		return
	}
	start := 4
	if packet[3]&0x20 != 0 {
		length := int(packet[4])
		if length > 0 && packet[5]&0x10 != 0 && length >= 7 {
			pcr := shiftTimestamp(uint64(packet[6])<<25|uint64(packet[7])<<17|uint64(packet[8])<<9|uint64(packet[9])<<1|uint64(packet[10])>>7, offset)
			packet[6], packet[7], packet[8], packet[9] = byte(pcr>>25), byte(pcr>>17), byte(pcr>>9), byte(pcr>>1)
			packet[10] = packet[10]&0x7f | byte(pcr<<7)
		}
		start += 1 + length
	}
	if packet[1]&0x40 == 0 || packet[3]&0x10 == 0 || start+19 > tsPacketSize {
		return
	}
	pes := packet[start:]
	if pes[0] != 0 || pes[1] != 0 || pes[2] != 1 {
		return
	}
	flags := pes[7] >> 6
	if flags&0x02 != 0 {
		rewriteTimestamp(pes[9:14], offset)
	}
	if flags == 0x03 {
		rewriteTimestamp(pes[14:19], offset)
	}
}

func rewriteTimestamp(field []byte, offset int64) {
	ts := uint64(field[0]&0x0e)<<29 | uint64(field[1])<<22 | uint64(field[2]&0xfe)<<14 | uint64(field[3])<<7 | uint64(field[4])>>1
	shifted := tsPTSBytes(shiftTimestamp(ts, offset))
	shifted[0] = field[0]&0xf0 | shifted[0]&0x0f // keep the '0010'/'0011'/'0001' prefix
	copy(field, shifted)
}

// tsAnchor places a segment's discontinuity group on the output timeline: the group's first
// segment seen starts at ticks (90 kHz), and the rest of the group keeps its timing relative to it.
// Ads restart their clocks; anchored to the shared program date-time, a master's audio and video
// playlists stay in step across them, where FFmpeg (one timestamp correction per input) would
// apply the video's jump to audio that has not jumped yet.
type tsAnchor struct {
	group int
	ticks int64
	ok    bool
}

// tsAnchorHeadroom starts the timeline a minute in.
const tsAnchorHeadroom = 60 * 90000

const tsTimestampMask = 1<<33 - 1

type tsElementary struct {
	pid        uint16
	streamType byte
}

// normalize rewrites one clear MPEG-TS segment, keeping only streams of kind `only` (tsOther:
// video and audio); ok is false when it is left as it is (not TS, no PMT, or more than one video
// or audio stream).
func (l *tsLayout) normalize(segment []byte, only tsKind, anchor tsAnchor) (out []byte, ok bool) {
	if len(segment) < tsPacketSize || segment[0] != 0x47 {
		return nil, false
	}
	video, audio, found := tsSegmentStreams(segment)
	switch only {
	case tsVideo:
		audio = nil
	case tsAudio:
		video = nil
	}
	if !found || (video == nil && audio == nil) {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	changed := false
	if video != nil && video.streamType != l.videoType {
		l.videoType, changed = video.streamType, true
	}
	if audio != nil && audio.streamType != l.audioType {
		l.audioType, changed = audio.streamType, true
	}
	// A muxed playlist's stretch without audio (Pluto's bumpers, a channel's first segments) gets
	// silent AAC: FFmpeg maps the streams it finds when it starts, so audio that appears later
	// would never be mapped, and needs real AAC to learn its parameters.
	silence := only == tsOther && video != nil && audio == nil && (l.audioType == 0 || l.audioType == tsAACStreamType)
	if silence && l.audioType != tsAACStreamType {
		l.audioType, changed = tsAACStreamType, true
	}
	if changed {
		l.version = (l.version + 1) & 0x1f
	}
	// The group's anchor is its first segment's first video PTS (audio's in an audio playlist).
	reference := audio
	if video != nil {
		reference = video
	}
	offset := l.offsetFor(anchor, segment, reference.pid)
	pids := map[uint16]uint16{}
	if video != nil {
		pids[video.pid] = tsVideoPID
	}
	if audio != nil {
		pids[audio.pid] = tsAudioPID
	}
	tables := l.tablePackets()
	out = make([]byte, 0, len(segment)+len(tables))
	out = append(out, tables...)
	for i := 0; i+tsPacketSize <= len(segment); i += tsPacketSize {
		packet := segment[i : i+tsPacketSize]
		if packet[0] != 0x47 {
			continue
		}
		pid := uint16(packet[1]&0x1f)<<8 | uint16(packet[2])
		if pid == 0 && i > 0 {
			// Repeat the tables where the source repeats its own.
			out = append(out, l.tablePackets()...)
			continue
		}
		to, keep := pids[pid]
		if !keep {
			continue
		}
		rewritten := make([]byte, tsPacketSize)
		copy(rewritten, packet)
		rewritten[1] = rewritten[1]&0xe0 | byte(to>>8)
		rewritten[2] = byte(to)
		rewritten[3] = rewritten[3]&0xf0 | l.nextContinuity(to, rewritten[3]&0x10 != 0)
		shiftPacketTimestamps(rewritten, offset)
		out = append(out, rewritten...)
	}
	if silence {
		if first, last, ok := tsPTSRange(segment, video.pid); ok {
			out = append(out, l.silencePackets(shiftTimestamp(first, offset), shiftTimestamp(last, offset)+tsVideoFrameTicks)...)
		}
	}
	return out, true
}

const (
	// tsAACStreamType is ADTS AAC.
	tsAACStreamType = 0x0f
	// tsSilenceFrameTicks is one AAC frame (1024 samples at 48 kHz) in 90 kHz ticks.
	tsSilenceFrameTicks = 1920
	// tsVideoFrameTicks covers the last video frame's duration (a 30 fps frame).
	tsVideoFrameTicks = 3000
	// tsSilenceMaxTicks bounds the silence added to one segment (20 s).
	tsSilenceMaxTicks = 20 * 90000
)

// tsSilentAACFrame is one ADTS frame of AAC-LC silence, 48 kHz stereo.
var tsSilentAACFrame = []byte{0xff, 0xf1, 0x4c, 0x80, 0x01, 0xbf, 0xfc, 0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}

// silencePackets are audio PES packets of silent AAC on tsAudioPID from PTS `from` until `to`.
func (l *tsLayout) silencePackets(from, to uint64) []byte {
	if to <= from || to-from > tsSilenceMaxTicks {
		return nil
	}
	var out []byte
	for pts := from; pts < to; pts += tsSilenceFrameTicks {
		pes := []byte{0x00, 0x00, 0x01, 0xc0, 0x00, byte(8 + len(tsSilentAACFrame)), 0x80, 0x80, 0x05}
		pes = append(pes, tsPTSBytes(pts&(1<<33-1))...)
		pes = append(pes, tsSilentAACFrame...)
		packet := make([]byte, tsPacketSize)
		stuffing := tsPacketSize - 4 - len(pes) // adaptation field: length byte, flags, stuffing
		packet[0], packet[1], packet[2] = 0x47, 0x40|byte(tsAudioPID>>8), byte(tsAudioPID&0xff)
		packet[3] = 0x30 | l.nextContinuity(tsAudioPID, true)
		packet[4], packet[5] = byte(stuffing-1), 0x00
		for i := 6; i < 4+stuffing; i++ {
			packet[i] = 0xff
		}
		copy(packet[4+stuffing:], pes)
		out = append(out, packet...)
	}
	return out
}

func tsPTSBytes(pts uint64) []byte {
	return []byte{
		0x21 | byte(pts>>29)&0x0e,
		byte(pts >> 22),
		byte(pts>>14) | 0x01,
		byte(pts >> 7),
		byte(pts<<1) | 0x01,
	}
}

// tsPTSRange is the lowest and highest PTS of a PID's PES packets in a segment.
func tsPTSRange(segment []byte, pid uint16) (first, last uint64, ok bool) {
	for i := 0; i+tsPacketSize <= len(segment); i += tsPacketSize {
		packet := segment[i : i+tsPacketSize]
		if packet[0] != 0x47 || packet[1]&0x40 == 0 || uint16(packet[1]&0x1f)<<8|uint16(packet[2]) != pid || packet[3]&0x10 == 0 {
			continue
		}
		start := 4
		if packet[3]&0x20 != 0 {
			start += 1 + int(packet[4])
		}
		pes := packet[min(start, tsPacketSize):]
		if len(pes) < 14 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 || pes[7]&0x80 == 0 {
			continue
		}
		pts := uint64(pes[9]&0x0e)<<29 | uint64(pes[10])<<22 | uint64(pes[11]&0xfe)<<14 | uint64(pes[12])<<7 | uint64(pes[13])>>1
		if !ok || pts < first {
			first = pts
		}
		if !ok || pts > last {
			last = pts
		}
		ok = true
	}
	return first, last, ok
}

// nextContinuity numbers a PID's packets on across segments: a packet with payload advances the
// counter, one without repeats it.
func (l *tsLayout) nextContinuity(pid uint16, payload bool) byte {
	cc, seen := l.continuity[pid]
	if payload {
		if seen {
			cc = (cc + 1) & 0x0f
		}
		l.continuity[pid] = cc
	} else if !seen {
		l.continuity[pid] = 0
	}
	return cc
}

// tablePackets is a PAT and the PMT of the layout so far.
func (l *tsLayout) tablePackets() []byte {
	pat := []byte{
		0x00, 0xb0, 0x00, 0x00, 0x01, 0xc1, 0x00, 0x00, // table, length (set below), ts id 1, v0, current
		0x00, 0x01, 0xe0 | byte(tsPMTPID>>8), byte(tsPMTPID & 0xff), // program 1 → PMT PID
	}
	pcr := uint16(tsVideoPID)
	if l.videoType == 0 {
		pcr = tsAudioPID
	}
	pmt := []byte{
		0x02, 0xb0, 0x00, 0x00, 0x01, 0xc1 | l.version<<1, 0x00, 0x00, // table, length, program 1, version, current
		0xe0 | byte(pcr>>8), byte(pcr), 0xf0, 0x00, // PCR PID, no program descriptors
	}
	if l.videoType != 0 {
		pmt = append(pmt, l.videoType, 0xe0|byte(tsVideoPID>>8), byte(tsVideoPID&0xff), 0xf0, 0x00)
	}
	if l.audioType != 0 {
		pmt = append(pmt, l.audioType, 0xe0|byte(tsAudioPID>>8), byte(tsAudioPID&0xff), 0xf0, 0x00)
	}
	out := make([]byte, 0, 2*tsPacketSize)
	out = append(out, tsSectionPacket(0, pat, l.nextContinuity(0, true))...)
	return append(out, tsSectionPacket(tsPMTPID, pmt, l.nextContinuity(tsPMTPID, true))...)
}

// tsSectionPacket wraps a PSI section (its length field is filled in and its CRC appended) in one
// TS packet.
func tsSectionPacket(pid uint16, section []byte, cc byte) []byte {
	length := len(section) - 3 + 4
	section[1] = section[1]&0xf0 | byte(length>>8)
	section[2] = byte(length)
	crc := tsCRC32(section)
	packet := make([]byte, tsPacketSize)
	for i := range packet {
		packet[i] = 0xff
	}
	packet[0], packet[1], packet[2], packet[3], packet[4] = 0x47, 0x40|byte(pid>>8), byte(pid), 0x10|cc, 0x00
	n := copy(packet[5:], section)
	packet[5+n], packet[6+n], packet[7+n], packet[8+n] = byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc)
	return packet
}

// tsSegmentStreams reads a segment's first PAT and PMT: its single video and audio streams.
// found is false without a readable PMT, or with more than one stream of either kind.
func tsSegmentStreams(segment []byte) (video, audio *tsElementary, found bool) {
	pmtPID := -1
	for i := 0; i+tsPacketSize <= len(segment); i += tsPacketSize {
		packet := segment[i : i+tsPacketSize]
		if packet[0] != 0x47 || packet[1]&0x40 == 0 {
			continue
		}
		pid := int(packet[1]&0x1f)<<8 | int(packet[2])
		section := tsSection(packet)
		if section == nil {
			continue
		}
		switch {
		case pid == 0 && pmtPID < 0 && section[0] == 0x00:
			for p := 8; p+4 <= len(section)-4; p += 4 {
				if program := int(section[p])<<8 | int(section[p+1]); program != 0 {
					pmtPID = int(section[p+2]&0x1f)<<8 | int(section[p+3])
					break
				}
			}
		case pid == pmtPID && section[0] == 0x02:
			if len(section) < 16 {
				return nil, nil, false
			}
			infoLength := int(section[10]&0x0f)<<8 | int(section[11])
			for p := 12 + infoLength; p+5 <= len(section)-4; {
				es := &tsElementary{pid: uint16(section[p+1]&0x1f)<<8 | uint16(section[p+2]), streamType: section[p]}
				switch tsStreamKind(es.streamType) {
				case tsVideo:
					if video != nil {
						return nil, nil, false
					}
					video = es
				case tsAudio:
					if audio != nil {
						return nil, nil, false
					}
					audio = es
				}
				p += 5 + (int(section[p+3]&0x0f)<<8 | int(section[p+4]))
			}
			return video, audio, true
		}
	}
	return nil, nil, false
}

// tsSection is the PSI section starting in a packet (payload unit start), within the packet.
func tsSection(packet []byte) []byte {
	start := 4
	if packet[3]&0x20 != 0 {
		start += 1 + int(packet[4])
	}
	if packet[3]&0x10 == 0 || start >= tsPacketSize {
		return nil
	}
	start += 1 + int(packet[start]) // pointer field
	if start+3 > tsPacketSize {
		return nil
	}
	length := int(packet[start+1]&0x0f)<<8 | int(packet[start+2])
	end := start + 3 + length
	if length < 9 || end > tsPacketSize {
		return nil
	}
	return packet[start:end]
}

// tsCRC32 is MPEG-2's CRC-32 (polynomial 0x04C11DB7, no reflection, initial 0xFFFFFFFF).
func tsCRC32(data []byte) uint32 {
	crc := uint32(0xffffffff)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
