package handlers

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"strings"
)

// hevcCodecString formats an hvcC record per ISO/IEC 14496-15 Annex E.
func hevcCodecString(prefix string, p []byte) string {
	var sb strings.Builder
	sb.WriteString(prefix)
	sb.WriteByte('.')
	if space := p[1] >> 6; space > 0 {
		sb.WriteByte('A' + space - 1)
	}
	fmt.Fprintf(&sb, "%d", p[1]&0x1f)
	fmt.Fprintf(&sb, ".%X", bits.Reverse32(binary.BigEndian.Uint32(p[2:6])))
	tier := byte('L')
	if p[1]&0x20 != 0 {
		tier = 'H'
	}
	fmt.Fprintf(&sb, ".%c%d", tier, p[12])
	constraints := p[6:12]
	n := len(constraints)
	for n > 0 && constraints[n-1] == 0 {
		n--
	}
	for _, c := range constraints[:n] {
		fmt.Fprintf(&sb, ".%X", c)
	}
	return sb.String()
}

// av1CodecString formats an av1C record as "av01.P.LLT.DD".
func av1CodecString(p []byte) string {
	profile := p[1] >> 5
	level := p[1] & 0x1f
	tier := 'M'
	if p[2]&0x80 != 0 {
		tier = 'H'
	}
	depth := 8
	if p[2]&0x40 != 0 {
		depth = 10
		if p[2]&0x20 != 0 {
			depth = 12
		}
	}
	return fmt.Sprintf("av01.%d.%02d%c.%02d", profile, level, tier, depth)
}

func fmp4AudioCodec(e fmp4SampleEntry) (string, error) {
	switch e.format {
	case "mp4a":
		esds, ok := findFMP4Box(e.children, "esds")
		if !ok {
			return "mp4a.40.2", nil
		}
		return mp4aCodecString(esds.payload())
	case ".mp3":
		return "mp4a.6B", nil
	case "ac-3", "ec-3", "fLaC":
		return e.format, nil
	case "Opus":
		return "opus", nil
	}
	return "", fmt.Errorf("fmp4: unsupported audio sample entry %q", e.format)
}

// mp4aCodecString reads the object type (and AAC audio object type) from an
// esds payload.
func mp4aCodecString(esds []byte) (string, error) {
	if len(esds) < 4 {
		return "", fmt.Errorf("%w: esds", errFMP4Truncated)
	}
	tag, es, _, err := readMP4Descriptor(esds[4:])
	if err != nil {
		return "", err
	}
	if tag != 0x03 || len(es) < 3 {
		return "", errors.New("fmp4: esds without ES_Descriptor")
	}
	flags := es[2]
	es = es[3:]
	if flags&0x80 != 0 { // streamDependenceFlag
		es = es[min(2, len(es)):]
	}
	if flags&0x40 != 0 && len(es) > 0 { // URL_Flag
		es = es[min(1+int(es[0]), len(es)):]
	}
	if flags&0x20 != 0 { // OCRstreamFlag
		es = es[min(2, len(es)):]
	}
	for len(es) > 0 {
		tag, dc, rest, err := readMP4Descriptor(es)
		if err != nil {
			return "", err
		}
		es = rest
		if tag != 0x04 {
			continue
		}
		if len(dc) < 13 {
			return "", fmt.Errorf("%w: DecoderConfigDescriptor", errFMP4Truncated)
		}
		oti := dc[0]
		if oti != 0x40 {
			return fmt.Sprintf("mp4a.%X", oti), nil
		}
		for sub := dc[13:]; len(sub) > 0; {
			tag, dsi, rest, err := readMP4Descriptor(sub)
			if err != nil {
				return "", err
			}
			sub = rest
			if tag != 0x05 || len(dsi) == 0 {
				continue
			}
			aot := int(dsi[0] >> 3)
			if aot == 31 {
				if len(dsi) < 2 {
					return "", fmt.Errorf("%w: AudioSpecificConfig", errFMP4Truncated)
				}
				aot = 32 + int(dsi[0]&0x07)<<3 + int(dsi[1]>>5)
			}
			return fmt.Sprintf("mp4a.40.%d", aot), nil
		}
		return "mp4a.40.2", nil
	}
	return "", errors.New("fmp4: esds without DecoderConfigDescriptor")
}

// readMP4Descriptor reads one MPEG-4 descriptor (tag, expandable size) and
// returns its body and the bytes following it.
func readMP4Descriptor(b []byte) (tag byte, body, rest []byte, err error) {
	if len(b) < 2 {
		return 0, nil, nil, fmt.Errorf("%w: descriptor", errFMP4Truncated)
	}
	tag = b[0]
	size, i := 0, 1
	for ; i <= 4; i++ {
		if i >= len(b) {
			return 0, nil, nil, fmt.Errorf("%w: descriptor size", errFMP4Truncated)
		}
		size = size<<7 | int(b[i]&0x7f)
		if b[i]&0x80 == 0 {
			break
		}
	}
	if i > 4 {
		return 0, nil, nil, errors.New("fmp4: descriptor size too long")
	}
	b = b[i+1:]
	if size > len(b) {
		return 0, nil, nil, fmt.Errorf("%w: descriptor 0x%02x claims %d bytes, %d available", errFMP4Truncated, tag, size, len(b))
	}
	return tag, b[:size], b[size:], nil
}

// DolbyVisionCodecString returns "dvh1.PP.LL" (e.g. "dvh1.08.06") from a
// dvcC/dvvC box of the first video track, plus the
// bl_signal_compatibility_id; ok=false when no DV config is present. The
// prefix follows the base codec: dvh1/dvhe for HEVC, dav1 for AV1,
// dva1/dvav for AVC.
func DolbyVisionCodecString(init []byte) (codec string, compatibilityID int, ok bool) {
	defer func() {
		if recover() != nil {
			codec, compatibilityID, ok = "", 0, false
		}
	}()

	entries, err := fmp4SampleEntries(init)
	if err != nil {
		return "", 0, false
	}
	v, found := firstFMP4Entry(entries, "vide")
	if !found {
		return "", 0, false
	}
	var cfg fmp4Box
	for _, typ := range []string{"dvcC", "dvvC", "dvwC"} {
		if cfg, found = findFMP4Box(v.children, typ); found {
			break
		}
	}
	if !found || len(cfg.payload()) < 5 {
		return "", 0, false
	}
	p := cfg.payload()
	profile := int(p[2] >> 1)
	level := int(p[2]&0x01)<<5 | int(p[3]>>3)
	compatibilityID = int(p[4] >> 4)

	prefix := "dvh1"
	switch v.format {
	case "dvh1", "dvhe", "dav1", "dva1", "dvav":
		prefix = v.format
	case "hev1":
		prefix = "dvhe"
	case "av01":
		prefix = "dav1"
	case "avc1":
		prefix = "dva1"
	case "avc3":
		prefix = "dvav"
	}
	return fmt.Sprintf("%s.%02d.%02d", prefix, profile, level), compatibilityID, true
}
