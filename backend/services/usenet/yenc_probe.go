package usenet

import (
	"bufio"
	"bytes"
	"errors"
	"hash/crc32"
	"io"
	"strconv"
)

// articleProbe is what a health probe learned about an article that a
// provider delivered.
type articleProbe struct {
	headers    yencPart
	hasHeaders bool
	// decoded is the number of decoded body bytes, -1 when unknown (the
	// article was not yEnc encoded).
	decoded     int64
	crcMismatch bool
}

// yencPart holds an article's =ybegin/=ypart values. offset is 0-based.
type yencPart struct {
	name     string
	fileSize int64
	part     int64
	total    int64
	offset   int64
	partSize int64
}

// readYencBody reads a dot-unstuffed article body to its end, decoding the
// yEnc data to count its bytes and check its CRC. A body without =ybegin
// is drained and reported without headers.
func readYencBody(r io.Reader) (articleProbe, error) {
	br := bufio.NewReaderSize(r, 32<<10)
	probe := articleProbe{decoded: -1}
	var (
		inData  bool
		hasPart bool
		decoded int64
		wantCRC int64 = -1
		crc           = crc32.NewIEEE()
		buf           = make([]byte, 0, 1024)
		// escaped carries a "=" that ended a fragment of an over-long line.
		escaped bool
	)
	for {
		line, err := br.ReadSlice('\n')
		fragment := false
		if errors.Is(err, bufio.ErrBufferFull) {
			// A line this long is not yEnc data; keep reading it as such
			// anyway, the size check will catch a broken body.
			err, fragment = nil, true
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		switch {
		case bytes.HasPrefix(trimmed, []byte("=ybegin ")):
			probe.hasHeaders, inData = true, true
			f := yencFields(trimmed)
			probe.headers.part = f.int("part")
			probe.headers.total = f.int("total")
			probe.headers.fileSize = f.int("size")
			probe.headers.name = f.name
		case probe.hasHeaders && bytes.HasPrefix(trimmed, []byte("=ypart ")):
			f := yencFields(trimmed)
			begin, end := f.int("begin"), f.int("end")
			if begin > 0 && end >= begin {
				hasPart = true
				probe.headers.offset = begin - 1
				probe.headers.partSize = end - begin + 1
			}
		case probe.hasHeaders && bytes.HasPrefix(trimmed, []byte("=yend")):
			inData = false
			f := yencFields(trimmed)
			if v, ok := f.values["pcrc32"]; ok {
				wantCRC = parseHex(v)
			} else if v, ok := f.values["crc32"]; ok && !hasPart && probe.headers.part == 0 && probe.headers.total <= 1 {
				// crc32 is the whole file's: only a single-part article can be
				// checked against it.
				wantCRC = parseHex(v)
			}
		case inData && len(trimmed) > 0:
			buf = buf[:0]
			for i := 0; i < len(trimmed); i++ {
				c := trimmed[i]
				switch {
				case escaped:
					c, escaped = c-64, false
				case c == '=' && i+1 < len(trimmed):
					i++
					c = trimmed[i] - 64
				case c == '=' && fragment:
					escaped = true
					continue
				}
				buf = append(buf, c-42)
			}
			decoded += int64(len(buf))
			crc.Write(buf)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return articleProbe{}, err
		}
	}
	if !probe.hasHeaders {
		return probe, nil
	}
	if !hasPart && probe.headers.total <= 1 {
		// A single-part article without =ypart is the whole file.
		probe.headers.partSize = probe.headers.fileSize
	}
	probe.decoded = decoded
	probe.crcMismatch = wantCRC >= 0 && uint32(wantCRC) != crc.Sum32()
	return probe, nil
}

type yencLine struct {
	values map[string]string
	name   string
}

func (l yencLine) int(key string) int64 {
	v, err := strconv.ParseInt(l.values[key], 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// yencFields parses "key=value" pairs; name= runs to the end of the line.
func yencFields(line []byte) yencLine {
	out := yencLine{values: map[string]string{}}
	s := string(line)
	if i := indexField(s, "name="); i >= 0 {
		out.name = s[i+len("name="):]
		s = s[:i]
	}
	for _, field := range bytes.Fields([]byte(s)) {
		if k, v, ok := bytes.Cut(field, []byte("=")); ok && len(k) > 0 {
			out.values[string(k)] = string(v)
		}
	}
	return out
}

// indexField finds key at the start of a space-separated field.
func indexField(s, key string) int {
	for i := 0; i+len(key) <= len(s); i++ {
		if s[i:i+len(key)] == key && (i == 0 || s[i-1] == ' ') {
			return i
		}
	}
	return -1
}

func parseHex(s string) int64 {
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return -1
	}
	return int64(v)
}
