package plexbridge

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// Reading and writing the little of MP4 and MPEG-TS that DASH takes.

// holdsHEVC reports whether the picture of an HLS segment, with its init
// segment in front if it has one, is HEVC.
func holdsHEVC(data []byte) bool {
	return tsNames(data, 0x24) || !isTS(data) && bytes.Contains(data[:min(len(data), 1<<16)], []byte("hvcC"))
}

func isTS(data []byte) bool { return len(data) >= 188 && data[0] == 0x47 }

// tsNames reports whether an MPEG-TS segment names a stream of a type: its
// programme map table lists them, in one of the first packets.
func tsNames(data []byte, kind byte) bool {
	if !isTS(data) {
		return false
	}
	for i := 0; i+188 <= len(data) && i < 188*100; i += 188 {
		pkt := data[i : i+188]
		if pkt[0] != 0x47 || pkt[1]&0x40 == 0 || pkt[3]&0x10 == 0 { // sync, start of a table, payload
			continue
		}
		at := 4
		if pkt[3]&0x20 != 0 {
			at += 1 + int(pkt[4])
		}
		if at >= len(pkt) {
			continue
		}
		at += 1 + int(pkt[at]) // to where the table begins
		if at+12 > len(pkt) || pkt[at] != 0x02 {
			continue
		}
		end := min(at+3+int(pkt[at+1]&0x0f)<<8+int(pkt[at+2])-4, len(pkt)) // without its checksum
		for at += 12 + int(pkt[at+10]&0x0f)<<8 + int(pkt[at+11]); at+5 <= end; at += 5 + int(pkt[at+3]&0x0f)<<8 + int(pkt[at+4]) {
			if pkt[at] == kind {
				return true
			}
		}
		return false
	}
	return false
}

// emptyFragment is a segment of a track that has nothing at that time, given
// in seconds.
func emptyFragment(init []byte, from, length float64) []byte {
	scale := float64(1000)
	if i := bytes.Index(init, []byte("mdhd")); i >= 0 {
		b := init[i+4:]
		at := 12
		if len(b) > 0 && b[0] == 1 {
			at = 20
		}
		if len(b) >= at+4 {
			scale = float64(binary.BigEndian.Uint32(b[at:]))
		}
	}
	box := func(kind string, body ...[]byte) []byte {
		b := append(make([]byte, 4), kind...)
		for _, part := range body {
			b = append(b, part...)
		}
		binary.BigEndian.PutUint32(b, uint32(len(b)))
		return b
	}
	u32 := func(n ...uint32) (b []byte) {
		for _, v := range n {
			b = binary.BigEndian.AppendUint32(b, v)
		}
		return b
	}
	// The flags: offsets count from this box, there is nothing for the
	// duration, which follows the number of the track.
	head := box("tfhd", u32(0x030008, 1, uint32(length*scale)))
	when := box("tfdt", u32(1<<24), binary.BigEndian.AppendUint64(nil, uint64(from*scale)))
	return append(box("moof", box("mfhd", u32(0, 1)), box("traf", head, when)), box("mdat")...)
}

// splitInit divides a fragmented MP4 after its moov box and drops the random
// access index at its end.
func splitInit(b []byte) (init, media []byte) {
	from := 0
	for off := 0; off+8 <= len(b); {
		size := int(binary.BigEndian.Uint32(b[off:]))
		if size < 8 || off+size > len(b) {
			return nil, nil
		}
		switch string(b[off+4 : off+8]) {
		case "moov":
			from = off + size
		case "mfra":
			b = b[:off]
			continue
		}
		off += size
	}
	return b[:from], b[from:]
}

// codecString reads the RFC 6381 name of an init segment's codec.
func codecString(init []byte) string {
	at := func(box string, need int) []byte {
		if i := bytes.Index(init, []byte(box)); i >= 0 && i+4+need <= len(init) {
			return init[i+4:]
		}
		return nil
	}
	if c := at("avcC", 4); c != nil {
		return fmt.Sprintf("avc1.%02X%02X%02X", c[1], c[2], c[3])
	}
	if c := at("hvcC", 13); c != nil {
		space := []string{"", "A", "B", "C"}[c[1]>>6]
		tier := "L"
		if c[1]&0x20 != 0 {
			tier = "H"
		}
		compat, flags := binary.BigEndian.Uint32(c[2:6]), uint32(0)
		for i := 0; i < 32; i++ { // written with its bits reversed
			flags |= (compat >> i & 1) << (31 - i)
		}
		out := fmt.Sprintf("hvc1.%s%d.%X.%s%d", space, c[1]&0x1f, flags, tier, c[12])
		constraints := bytes.TrimRight(c[6:12], "\x00")
		for _, x := range constraints {
			out += fmt.Sprintf(".%X", x)
		}
		return out
	}
	if c := at("av1C", 4); c != nil {
		tier, depth := "M", 8
		if c[2]&0x80 != 0 {
			tier = "H"
		}
		if c[2]&0x40 != 0 {
			depth = 10
		}
		return fmt.Sprintf("av01.%d.%02d%s.%02d", c[1]>>5, c[1]&0x1f, tier, depth)
	}
	if at("dec3", 0) != nil {
		return "ec-3"
	}
	if at("dac3", 0) != nil {
		return "ac-3"
	}
	return "mp4a.40.2"
}
