package hlsrelay

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// packedAudio is a packed audio segment as ARD sends it: two ID3v2.4 tags, the first with the
// transport stream timestamp, the second with the encoder's UTC time, then ADTS frames.
func packedAudio(ts uint64) []byte {
	stamp := make([]byte, 8)
	binary.BigEndian.PutUint64(stamp, ts)
	segment := id3Tag(4, 0, privFrame(4, "com.apple.streaming.transportStreamTimestamp", stamp))
	segment = append(segment, id3Tag(4, 0, privFrame(4, "com.elementaltechnologies.timestamp.utc", []byte("2026-12-19T18:27:11Z")))...)
	return append(segment, 0xFF, 0xF1, 0x50, 0x80, 0x01, 0x7F, 0xFC) // an ADTS header
}

// privFrame is an ID3 PRIV frame; version 4 writes its size syncsafe, version 3 plain.
func privFrame(version byte, owner string, data []byte) []byte {
	body := append([]byte(owner+"\x00"), data...)
	header := append([]byte("PRIV"), sizeBytes(version, len(body))...)
	return append(append(header, 0, 0), body...)
}

// id3Tag wraps frames in an ID3v2 tag with the given flags (0x40 extended header, 0x10 footer).
func id3Tag(version, flags byte, frames ...[]byte) []byte {
	var body []byte
	if flags&0x40 != 0 { // a 6-byte extended header (v4) or 10-byte one (v3)
		if version == 4 {
			body = append(body, 0, 0, 0, 6, 1, 0)
		} else {
			body = append(body, 0, 0, 0, 6, 0, 0, 0, 0, 0, 0)
		}
	}
	for _, f := range frames {
		body = append(body, f...)
	}
	tag := append([]byte{'I', 'D', '3', version, 0, flags}, sizeBytes(4, len(body))...)
	tag = append(tag, body...)
	if flags&0x10 != 0 {
		tag = append(tag, append([]byte{'3', 'D', 'I', version, 0, flags}, sizeBytes(4, len(body))...)...)
	}
	return tag
}

func sizeBytes(version byte, size int) []byte {
	if version == 4 {
		return []byte{byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f), byte(size >> 7 & 0x7f), byte(size & 0x7f)}
	}
	return binary.BigEndian.AppendUint32(nil, uint32(size))
}

func packedTimestamp(t *testing.T, segment []byte) uint64 {
	t.Helper()
	field, ok := packedAudioTimestamp(segment)
	if !ok {
		t.Fatal("no timestamp in the packed audio")
	}
	return binary.BigEndian.Uint64(field)
}

func TestPackedAudioTimestamp(t *testing.T) {
	if got := packedTimestamp(t, packedAudio(8589934000)); got != 8589934000 {
		t.Fatalf("timestamp %d", got)
	}
	for name, segment := range map[string][]byte{
		"TS":        tsFixture(),
		"truncated": packedAudio(1)[:40],
		"no PRIV":   append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 0}, 0xFF, 0xF1),
	} {
		if _, ok := packedAudioTimestamp(segment); ok {
			t.Errorf("%s: found a timestamp", name)
		}
	}
}

func TestAnchorPackedAudioKeepsItsGroupsTiming(t *testing.T) {
	l := newTSLayout()
	first, second := packedAudio(900000), packedAudio(900000+2*90000)
	if !l.anchorPackedAudio(first, tsAnchor{group: 0, ticks: tsAnchorHeadroom, ok: true}) ||
		!l.anchorPackedAudio(second, tsAnchor{group: 0, ticks: 12345, ok: true}) { // the group's offset holds
		t.Fatal("not anchored")
	}
	if a, b := packedTimestamp(t, first), packedTimestamp(t, second); a != tsAnchorHeadroom || b != tsAnchorHeadroom+2*90000 {
		t.Fatalf("anchored to %d and %d", a, b)
	}
	unanchored := packedAudio(900000)
	if l.anchorPackedAudio(unanchored, tsAnchor{}) || packedTimestamp(t, unanchored) != 900000 {
		t.Fatal("moved without an anchor")
	}
}

// A master's packed audio rendition is served on the relay's timeline, where its video goes.
func TestRelayAnchorsPackedAudioRendition(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/master.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"de\",DEFAULT=YES,URI=\"audio.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=5000000,AUDIO=\"a\"\nvideo.m3u8\n")
		case r.URL.Path == "/audio.m3u8":
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-PROGRAM-DATE-TIME:2026-12-19T11:00:46.860+01:00\n#EXTINF:2,\naudio/7.aac\n")
		case strings.HasPrefix(r.URL.Path, "/audio/"):
			w.Write(packedAudio(5_000_000_000))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	relay, err := StartNormalized(context.Background(), upstream.URL+"/master.m3u8", nil, &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	master, _ := readURL(t, relay.URL)
	audio := uriAttribute.FindStringSubmatch(string(master))
	if audio == nil {
		t.Fatalf("no audio rendition:\n%s", master)
	}
	playlist, _ := readURL(t, audio[1])
	segment := uris(strings.Split(string(playlist), "\n"))
	if len(segment) != 1 {
		t.Fatalf("audio playlist:\n%s", playlist)
	}
	data, _ := readURL(t, segment[0])
	if got := packedTimestamp(t, data); got != tsAnchorHeadroom {
		t.Fatalf("the first audio segment begins at %d, want %d", got, tsAnchorHeadroom)
	}
}

// The timestamp is found in any of the leading tags, in v2.3 and v2.4 tags, behind an extended
// header and before a footer; a frame that overruns its tag is no timestamp.
func TestPackedAudioTimestampLayouts(t *testing.T) {
	stamp := binary.BigEndian.AppendUint64(nil, 4242)
	ts := func(version byte) []byte {
		return privFrame(version, "com.apple.streaming.transportStreamTimestamp", stamp)
	}
	utc := privFrame(4, "com.elementaltechnologies.timestamp.utc", []byte("2026-12-19T18:27:11Z"))
	adts := []byte{0xFF, 0xF1, 0x50, 0x80}
	for name, segment := range map[string][]byte{
		"ARD":                  packedAudio(4242),
		"second tag":           append(append(id3Tag(4, 0, utc), id3Tag(4, 0, ts(4))...), adts...),
		"second frame":         append(id3Tag(4, 0, utc, ts(4)), adts...),
		"v2.3":                 append(id3Tag(3, 0, ts(3)), adts...),
		"v2.3 extended header": append(id3Tag(3, 0x40, ts(3)), adts...),
		"v2.4 extended header": append(id3Tag(4, 0x40, ts(4)), adts...),
		"footer, then a tag":   append(append(id3Tag(4, 0x10, utc), id3Tag(4, 0, ts(4))...), adts...),
	} {
		field, ok := packedAudioTimestamp(segment)
		if !ok || binary.BigEndian.Uint64(field) != 4242 {
			t.Errorf("%s: timestamp %v %v", name, field, ok)
		}
	}
	overrun := id3Tag(4, 0, ts(4))
	overrun[10+7] = 0x7f // the frame claims more than the tag holds
	if _, ok := packedAudioTimestamp(append(overrun, adts...)); ok {
		t.Error("overrunning frame: found a timestamp")
	}
}

// A timestamp moved past 2^33 wraps like a TS timestamp.
func TestAnchorPackedAudioWraps(t *testing.T) {
	l := newTSLayout()
	near := uint64(1<<33 - 90000)
	if !l.anchorPackedAudio(packedAudio(90000), tsAnchor{group: 1, ticks: int64(near), ok: true}) {
		t.Fatal("not anchored")
	}
	later := packedAudio(3 * 90000) // two seconds on: past the wrap
	if !l.anchorPackedAudio(later, tsAnchor{group: 1, ok: true}) {
		t.Fatal("not anchored")
	}
	if got := packedTimestamp(t, later); got != 90000 {
		t.Fatalf("timestamp %d, want 90000 after the wrap", got)
	}
}
