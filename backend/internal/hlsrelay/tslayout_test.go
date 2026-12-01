package hlsrelay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"net/url"
	"strings"
	"testing"
)

type testES struct {
	pid        uint16
	streamType byte
}

// testSegment builds a TS segment: a PAT, a PMT on pmtPID listing streams in order, then
// `payloads` payload packets for each stream (and one on 0x1fff-free PID 0x200 for ID3).
func testSegment(pmtPID uint16, streams []testES, payloads int) []byte {
	pat := []byte{0x00, 0xb0, 0, 0x00, 0x01, 0xc1, 0x00, 0x00, 0x00, 0x01, 0xe0 | byte(pmtPID>>8), byte(pmtPID)}
	pmt := []byte{0x02, 0xb0, 0, 0x00, 0x01, 0xc1, 0x00, 0x00, 0xe0 | byte(streams[0].pid>>8), byte(streams[0].pid), 0xf0, 0x00}
	for _, s := range streams {
		pmt = append(pmt, s.streamType, 0xe0|byte(s.pid>>8), byte(s.pid), 0xf0, 0x00)
	}
	seg := append(tsSectionPacket(0, pat, 0), tsSectionPacket(pmtPID, pmt, 0)...)
	for i := 0; i < payloads; i++ {
		for _, s := range streams {
			packet := make([]byte, tsPacketSize)
			packet[0], packet[1], packet[2], packet[3] = 0x47, byte(s.pid>>8), byte(s.pid), 0x10|byte(i&0x0f)
			for j := 4; j < tsPacketSize; j++ {
				packet[j] = s.streamType // marks which stream a payload came from
			}
			seg = append(seg, packet...)
		}
	}
	return seg
}

type outPacket struct {
	pid     uint16
	cc      byte
	payload byte
}

func readPackets(t *testing.T, seg []byte) (packets []outPacket, pmtOrder []testES) {
	t.Helper()
	for i := 0; i+tsPacketSize <= len(seg); i += tsPacketSize {
		p := seg[i : i+tsPacketSize]
		pid := uint16(p[1]&0x1f)<<8 | uint16(p[2])
		if pid == tsPMTPID && pmtOrder == nil {
			section := tsSection(p)
			if tsCRC32(section) != 0 {
				t.Fatalf("PMT CRC does not check")
			}
			for q := 12; q+5 <= len(section)-4; q += 5 {
				pmtOrder = append(pmtOrder, testES{pid: uint16(section[q+1]&0x1f)<<8 | uint16(section[q+2]), streamType: section[q]})
			}
		}
		packets = append(packets, outPacket{pid: pid, cc: p[3] & 0x0f, payload: p[4]})
	}
	return packets, pmtOrder
}

// An ad that lists audio before video on other PIDs, with an ID3 stream, comes out in the
// content's layout: video on 0x100, audio on 0x101, the PMT in that order, ID3 dropped, and
// continuity counters running on from the previous segment.
func TestTSLayoutKeepsOneLayoutAcrossSegments(t *testing.T) {
	layout := newTSLayout()
	content := testSegment(0x1000, []testES{{0x100, 0x1b}, {0x101, 0x0f}}, 3)
	ad := testSegment(0x20, []testES{{0x300, 0x0f}, {0x301, 0x1b}, {0x302, 0x15}}, 3)
	var all []outPacket
	for _, seg := range [][]byte{content, ad} {
		out, ok := layout.normalize(seg, tsOther, tsAnchor{})
		if !ok {
			t.Fatalf("segment not normalized")
		}
		packets, order := readPackets(t, out)
		if len(order) != 2 || order[0] != (testES{tsVideoPID, 0x1b}) || order[1] != (testES{tsAudioPID, 0x0f}) {
			t.Fatalf("PMT = %+v", order)
		}
		all = append(all, packets...)
	}
	next := map[uint16]byte{}
	for _, p := range all {
		switch p.pid {
		case tsVideoPID:
			if p.payload != 0x1b {
				t.Fatalf("video PID carries stream type %#x payload", p.payload)
			}
		case tsAudioPID:
			if p.payload != 0x0f {
				t.Fatalf("audio PID carries stream type %#x payload", p.payload)
			}
		case 0, tsPMTPID:
		default:
			t.Fatalf("unexpected PID %#x in output", p.pid)
		}
		if want, seen := next[p.pid]; seen && p.cc != want {
			t.Fatalf("PID %#x continuity %d, want %d", p.pid, p.cc, want)
		}
		next[p.pid] = (p.cc + 1) & 0x0f
	}
}

// Audio seen once stays declared, so a later segment without it does not change the PMT.
func TestTSLayoutKeepsAudioDeclared(t *testing.T) {
	layout := newTSLayout()
	if _, ok := layout.normalize(testSegment(0x1000, []testES{{0x100, 0x1b}, {0x101, 0x0f}}, 1), tsOther, tsAnchor{}); !ok {
		t.Fatal("not normalized")
	}
	out, ok := layout.normalize(testSegment(0x1000, []testES{{0x100, 0x1b}}, 1), tsOther, tsAnchor{})
	if !ok {
		t.Fatal("not normalized")
	}
	if _, order := readPackets(t, out); len(order) != 2 {
		t.Fatalf("PMT = %+v, want video and audio", order)
	}
}

// A channel with two audio languages is left alone: picking one would change what FFmpeg selects.
func TestTSLayoutLeavesMultiAudioSegments(t *testing.T) {
	seg := testSegment(0x1000, []testES{{0x100, 0x1b}, {0x101, 0x0f}, {0x102, 0x0f}}, 1)
	if _, ok := newTSLayout().normalize(seg, tsOther, tsAnchor{}); ok {
		t.Fatal("multi-audio segment was rewritten")
	}
	if _, ok := newTSLayout().normalize([]byte("not a transport stream"), tsOther, tsAnchor{}); ok {
		t.Fatal("non-TS data was rewritten")
	}
}

func TestDecryptAES128(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 16)
	plain := []byte("segment bytes that are not block aligned")
	padded := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(16 - len(plain)%16)}, 16-len(plain)%16)...)
	iv := make([]byte, 16)
	iv[15] = 42
	block, _ := aes.NewCipher(key)
	encrypted := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(encrypted, padded)
	got, err := decryptAES128(encrypted, key, "2a")
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("decrypt = %q, %v", got, err)
	}
}

// A media playlist's AES-128 key tags become METHOD=NONE and each segment carries its key and IV
// (the media sequence when the tag gives none).
func TestRewriteLayoutPlaylist(t *testing.T) {
	relay := &Relay{base: "http://relay", resources: map[string]entry{}, paths: map[resource]string{}, layout: true}
	body := "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:9\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\"\n#EXTINF:5,\na.ts\n" +
		"#EXT-X-DISCONTINUITY\n#EXT-X-KEY:METHOD=NONE\n#EXTINF:5,\nad.ts\n" +
		"#EXT-X-KEY:METHOD=AES-128,URI=\"k.key\",IV=0x0000000000000000000000000000ABCD\n#EXTINF:5,\nb.ts\n"
	base, _ := url.Parse("https://cdn.example/live/v.m3u8")
	out, err := relay.rewritePlaylist(body, base)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "AES-128") || strings.Count(out, "#EXT-X-KEY:METHOD=NONE") != 3 {
		t.Fatalf("playlist =\n%s", out)
	}
	want := map[string]resource{
		"https://cdn.example/live/a.ts":  {url: "https://cdn.example/live/a.ts", layout: base.String(), key: "https://cdn.example/live/k.key", iv: "00000000000000000000000000000009"},
		"https://cdn.example/live/ad.ts": {url: "https://cdn.example/live/ad.ts", layout: base.String(), discontinuity: 1},
		"https://cdn.example/live/b.ts":  {url: "https://cdn.example/live/b.ts", layout: base.String(), key: "https://cdn.example/live/k.key", iv: "0000000000000000000000000000abcd", discontinuity: 1},
	}
	for _, e := range relay.resources {
		if w, ok := want[e.url]; !ok || w != e.resource {
			t.Fatalf("resource %+v, want %+v", e.resource, w)
		}
		delete(want, e.url)
	}
	if len(want) != 0 {
		t.Fatalf("missing resources %v", want)
	}
	// Masters and byte-range playlists keep the plain relay.
	if layoutPlaylistEligible(strings.Split("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv.m3u8", "\n")) ||
		layoutPlaylistEligible(strings.Split("#EXTM3U\n#EXT-X-BYTERANGE:10@0\n#EXTINF:5,\na.ts", "\n")) {
		t.Fatal("ineligible playlist accepted")
	}
}

// In a variant whose audio comes from a rendition, an ad's muxed audio is dropped: FFmpeg reads
// the rendition's audio, and a second audio stream on another timeline would compete with it.
func TestTSLayoutKeepsOnlyTheVariantsKind(t *testing.T) {
	layout := newTSLayout()
	out, ok := layout.normalize(testSegment(0x20, []testES{{0x300, 0x0f}, {0x301, 0x1b}}, 2), tsVideo, tsAnchor{})
	if !ok {
		t.Fatal("not normalized")
	}
	packets, order := readPackets(t, out)
	if len(order) != 1 || order[0] != (testES{tsVideoPID, 0x1b}) {
		t.Fatalf("PMT = %+v, want video only", order)
	}
	for _, p := range packets {
		if p.pid == tsAudioPID {
			t.Fatal("audio kept in a video-only playlist")
		}
	}
}

func TestMasterRewriteMarksRenditionKinds(t *testing.T) {
	relay := &Relay{base: "http://relay", resources: map[string]entry{}, paths: map[resource]string{}, layout: true}
	body := "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",DEFAULT=YES,URI=\"https://cdn/a.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"a\"\nhttps://cdn/v.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nhttps://cdn/m.m3u8\n"
	base, _ := url.Parse("http://127.0.0.1/master.m3u8")
	if _, err := relay.rewritePlaylist(body, base); err != nil {
		t.Fatal(err)
	}
	want := map[string]tsKind{"https://cdn/a.m3u8": tsAudio, "https://cdn/v.m3u8": tsVideo, "https://cdn/m.m3u8": tsOther}
	for _, e := range relay.resources {
		if want[e.url] != e.only {
			t.Fatalf("%s only = %v, want %v", e.url, e.only, want[e.url])
		}
	}
}

// testPESSegment is a segment whose streams each carry one PES per pts, timed by pts (90 kHz).
func testPESSegment(streams []testES, pts ...uint64) []byte {
	seg := testSegment(0x1000, streams, 0)
	for _, ts := range pts {
		for _, s := range streams {
			pes := append([]byte{0x00, 0x00, 0x01, 0xe0, 0x00, 0x00, 0x80, 0x80, 0x05}, tsPTSBytes(ts)...)
			packet := make([]byte, tsPacketSize)
			packet[0], packet[1], packet[2], packet[3] = 0x47, 0x40|byte(s.pid>>8), byte(s.pid), 0x10
			copy(packet[4:], pes)
			seg = append(seg, packet...)
		}
	}
	return seg
}

func outputPTS(out []byte, pid uint16) (pts []uint64) {
	for i := 0; i+tsPacketSize <= len(out); i += tsPacketSize {
		if first, _, ok := tsPTSRange(out[i:i+tsPacketSize], pid); ok {
			pts = append(pts, first)
		}
	}
	return pts
}

// A muxed segment without audio gets silent AAC frames covering its video, so FFmpeg maps audio
// from the start.
func TestTSLayoutFillsVideoOnlyStretchWithSilence(t *testing.T) {
	out, ok := newTSLayout().normalize(testPESSegment([]testES{{0x100, 0x1b}}, 90000, 90000+3000), tsOther, tsAnchor{})
	if !ok {
		t.Fatal("not normalized")
	}
	if _, order := readPackets(t, out); len(order) != 2 || order[1] != (testES{tsAudioPID, tsAACStreamType}) {
		t.Fatalf("PMT = %+v, want video and AAC", order)
	}
	audio := outputPTS(out, tsAudioPID)
	// 90000 .. 90000+3000+3000 in 1920-tick frames.
	if len(audio) != 4 || audio[0] != 90000 || audio[3] != 90000+3*tsSilenceFrameTicks {
		t.Fatalf("silence PTS = %v", audio)
	}
	// Not in a video-only playlist (its audio comes from a rendition).
	if out, _ := newTSLayout().normalize(testPESSegment([]testES{{0x100, 0x1b}}, 90000), tsVideo, tsAnchor{}); len(outputPTS(out, tsAudioPID)) != 0 {
		t.Fatal("silence added to a video-only playlist")
	}
}

// Each discontinuity group's timestamps start at its anchor, so an ad that restarts its clock
// continues the timeline.
func TestTSLayoutAnchorsDiscontinuityGroups(t *testing.T) {
	layout := newTSLayout()
	streams := []testES{{0x100, 0x1b}, {0x101, 0x0f}}
	content, _ := layout.normalize(testPESSegment(streams, 16000*90000, 16000*90000+3000), tsOther, tsAnchor{group: 4, ticks: tsAnchorHeadroom, ok: true})
	later, _ := layout.normalize(testPESSegment(streams, 16005*90000), tsOther, tsAnchor{group: 4, ticks: 0, ok: true}) // same group: keeps its shift
	ad, _ := layout.normalize(testPESSegment(streams, 90000), tsOther, tsAnchor{group: 5, ticks: tsAnchorHeadroom + 10*90000, ok: true})
	for _, c := range []struct {
		out  []byte
		want uint64
	}{{content, tsAnchorHeadroom}, {later, tsAnchorHeadroom + 5*90000}, {ad, tsAnchorHeadroom + 10*90000}} {
		for _, pid := range []uint16{tsVideoPID, tsAudioPID} {
			if got := outputPTS(c.out, pid); len(got) == 0 || got[0] != c.want {
				t.Fatalf("PID %#x PTS = %v, want first %d", pid, got, c.want)
			}
		}
	}
}
