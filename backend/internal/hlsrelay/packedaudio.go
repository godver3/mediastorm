package hlsrelay

import (
	"bytes"
	"encoding/binary"
)

// Packed audio (an audio rendition of raw AAC, AC-3 or MP3 segments, as ARD sends) carries its
// time in an ID3 tag at the start of each segment: a PRIV frame whose 8 bytes are the 90 kHz
// timestamp of the first sample (HLS spec, "Packed Audio"). When the video of a master is anchored
// to the program date-time, its audio has to move with it, or the two are hours apart and FFmpeg
// waits for audio that never catches up.

var transportStreamTimestampOwner = []byte("com.apple.streaming.transportStreamTimestamp\x00")

// packedAudioTimestamp finds a packed audio segment's timestamp field: the 8 bytes after the
// owner of its PRIV frame, in any of the ID3 tags the segment starts with (ARD sends two: the
// timestamp in the first, an encoder's UTC time in the second). ok is false for anything else.
func packedAudioTimestamp(segment []byte) (field []byte, ok bool) {
	at := 0
	for {
		field, next, isTag := id3Timestamp(segment, at)
		if field != nil || !isTag {
			return field, field != nil
		}
		at = next
	}
}

// id3Timestamp reads the ID3v2 tag at start: the timestamp field if the tag has one, where the
// tag ends, and whether there is a whole tag at start at all.
func id3Timestamp(segment []byte, start int) (field []byte, end int, isTag bool) {
	if len(segment)-start < 10 || !bytes.Equal(segment[start:start+3], []byte("ID3")) {
		return nil, 0, false
	}
	header := segment[start : start+10]
	version := header[3]
	framesEnd := start + 10 + syncsafe(header[6:10])
	end = framesEnd
	if header[5]&0x10 != 0 && version == 4 { // footer
		end += 10
	}
	if end > len(segment) {
		return nil, 0, false
	}
	at := start + 10
	if header[5]&0x40 != 0 && version >= 3 { // extended header
		if at+4 > framesEnd {
			return nil, 0, false
		}
		if version == 4 {
			at += syncsafe(segment[at : at+4])
		} else {
			at += 4 + int(binary.BigEndian.Uint32(segment[at:at+4]))
		}
	}
	for at+10 <= framesEnd {
		id := segment[at : at+4]
		if id[0] == 0 { // padding
			break
		}
		size := int(binary.BigEndian.Uint32(segment[at+4 : at+8]))
		if version == 4 {
			size = syncsafe(segment[at+4 : at+8])
		}
		body := at + 10
		if size < 0 || body+size > framesEnd {
			return nil, 0, false
		}
		if bytes.Equal(id, []byte("PRIV")) && size == len(transportStreamTimestampOwner)+8 &&
			bytes.Equal(segment[body:body+len(transportStreamTimestampOwner)], transportStreamTimestampOwner) {
			return segment[body+len(transportStreamTimestampOwner) : body+size], end, true
		}
		at = body + size
	}
	return nil, end, true
}

func syncsafe(b []byte) int {
	return int(b[0]&0x7f)<<21 | int(b[1]&0x7f)<<14 | int(b[2]&0x7f)<<7 | int(b[3]&0x7f)
}

// anchorPackedAudio moves a packed audio segment's timestamp onto the relay's timeline as
// normalize moves a TS segment's, in place. It reports whether the segment was packed audio with
// a timestamp and an anchor to move it to.
func (l *tsLayout) anchorPackedAudio(segment []byte, anchor tsAnchor) bool {
	field, ok := packedAudioTimestamp(segment)
	if !ok || !anchor.ok {
		return false
	}
	ts := binary.BigEndian.Uint64(field) & tsTimestampMask
	l.mu.Lock()
	offset, known := l.offsets[anchor.group]
	if !known {
		if len(l.offsets) > 256 {
			clear(l.offsets)
		}
		offset = anchor.ticks - int64(ts)
		l.offsets[anchor.group] = offset
	}
	l.mu.Unlock()
	binary.BigEndian.PutUint64(field, shiftTimestamp(ts, offset))
	return true
}
