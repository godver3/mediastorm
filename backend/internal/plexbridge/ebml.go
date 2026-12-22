package plexbridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/bits"
)

// The parts of Matroska (EBML) needed to add a subtitle track to what ffmpeg
// wrote: elements are an ID, a length and a payload.
const (
	idEBML        = 0x1A45DFA3
	idSegment     = 0x18538067
	idInfo        = 0x1549A966
	idTracks      = 0x1654AE6B
	idCluster     = 0x1F43B675
	idTrackEntry  = 0xAE
	idTrackNumber = 0xD7
	idTrackUID    = 0x73C5
	idTrackType   = 0x83
	idFlagLacing  = 0x9C
	idLanguage    = 0x22B59C
	idCodecID     = 0x86
	idCodecData   = 0x63A2
	idTimestamp   = 0xE7
	idSimpleBlock = 0xA3
	idBlockGroup  = 0xA0
	idBlock       = 0xA1
	idDuration    = 0x9B
	idLength      = 0x4489 // of the whole file

	sizeUnknown = -1
)

var errMatroska = errors.New("damaged Matroska")

// element makes an element. The length takes eight bytes, which is always
// allowed.
func element(id uint32, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	out := elementID(id)
	out = binary.BigEndian.AppendUint64(out, 1<<56|uint64(len(body)))
	return append(out, body...)
}

func elementID(id uint32) []byte {
	return binary.BigEndian.AppendUint32(nil, id)[bits.LeadingZeros32(id)/8:]
}

func uintElement(id uint32, v uint64) []byte {
	return element(id, binary.BigEndian.AppendUint64(nil, v)[min(bits.LeadingZeros64(v)/8, 7):])
}

// nextElement reads the element b starts with; size is that of its payload.
func nextElement(b []byte) (id uint32, size, header int, err error) {
	if len(b) == 0 || b[0] < 0x10 {
		return 0, 0, 0, errMatroska
	}
	n := bits.LeadingZeros8(b[0]) + 1
	if len(b) <= n || b[n] == 0 {
		return 0, 0, 0, errMatroska
	}
	for _, x := range b[:n] {
		id = id<<8 | uint32(x)
	}
	l := bits.LeadingZeros8(b[n]) + 1
	if len(b) < n+l {
		return 0, 0, 0, errMatroska
	}
	v := uint64(b[n]) & (1<<(8-l) - 1)
	for _, x := range b[n+1 : n+l] {
		v = v<<8 | uint64(x)
	}
	if v == 1<<(7*l)-1 {
		return id, sizeUnknown, n + l, nil
	}
	if v > uint64(len(b)-n-l) {
		return 0, 0, 0, errMatroska
	}
	return id, int(v), n + l, nil
}

// cluster is a stretch of a segment's media, beginning at a time in ms.
type cluster struct {
	from int64
	data []byte
}

// splitMatroska takes a file of ffmpeg's apart: what describes it (the EBML
// header and what Info contains), its track entries and its clusters.
func splitMatroska(b []byte) (ebml, info, tracks []byte, media []cluster, err error) {
	for len(b) > 0 {
		id, size, head, err := nextElement(b)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if id == idSegment { // its content follows like its siblings
			b = b[head:]
			continue
		}
		if size == sizeUnknown {
			return nil, nil, nil, nil, errMatroska
		}
		whole, payload := b[:head+size], b[head:head+size]
		switch id {
		case idEBML:
			ebml = whole
		case idInfo: // without the length, which is that of this segment
			info = []byte{}
			for rest := payload; len(rest) > 0; {
				id, size, head, err := nextElement(rest)
				if err != nil || size == sizeUnknown {
					return nil, nil, nil, nil, errMatroska
				}
				if id != idLength {
					info = append(info, rest[:head+size]...)
				}
				rest = rest[head+size:]
			}
		case idTracks:
			tracks = payload
		case idCluster:
			c := cluster{data: whole}
			if id, size, head, err := nextElement(payload); err == nil && id == idTimestamp && size >= 0 && size <= 8 {
				for _, x := range payload[head : head+size] {
					c.from = c.from<<8 | int64(x)
				}
			}
			media = append(media, c)
		}
		b = b[head+size:]
	}
	if ebml == nil || info == nil || tracks == nil {
		return nil, nil, nil, nil, errMatroska
	}
	return ebml, info, tracks, media, nil
}

// The tracks' numbers: ffmpeg counts its own, picture and sound, from 1.
const (
	soundTrack    = 2
	subtitleTrack = 3
)

// renumber gives the blocks of a cluster with one track another number.
func renumber(b []byte, track byte) {
	for len(b) > 0 {
		id, size, head, err := nextElement(b)
		if err != nil || size == sizeUnknown {
			return
		}
		switch payload := b[head : head+size]; id {
		case idCluster, idBlockGroup:
			renumber(payload, track)
		case idSimpleBlock, idBlock:
			if size > 0 {
				payload[0] = 0x80 | track
			}
		}
		b = b[head+size:]
	}
}

// matroskaHeader is the beginning all segments of a stream share.
func matroskaHeader(ebml, info, tracks []byte, styled bool, language, script string) []byte {
	entry := [][]byte{uintElement(idTrackNumber, subtitleTrack), uintElement(idTrackUID, subtitleTrack), uintElement(idTrackType, 0x11), uintElement(idFlagLacing, 0)}
	if language == "" {
		language = "und"
	}
	entry = append(entry, element(idLanguage, []byte(language)))
	if styled {
		entry = append(entry, element(idCodecID, []byte("S_TEXT/ASS")), element(idCodecData, []byte(script)))
	} else {
		entry = append(entry, element(idCodecID, []byte("S_TEXT/UTF8")))
	}
	segment := append(elementID(idSegment), 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF) // of unknown length
	return bytes.Join([][]byte{ebml, segment, element(idInfo, info), element(idTracks, tracks, element(idTrackEntry, entry...))}, nil)
}

// cueCluster is a cluster with one subtitle line.
func cueCluster(from, to int64, text string) []byte {
	block := append([]byte{0x80 | subtitleTrack, 0, 0, 0}, text...) // track, time after the cluster's, flags
	return element(idCluster, uintElement(idTimestamp, uint64(max(from, 0))),
		element(idBlockGroup, element(idBlock, block), uintElement(idDuration, uint64(to-max(from, 0)))))
}
