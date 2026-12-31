package importer

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"html"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"novastream/internal/nzb/metadata"
	"novastream/internal/pool"
	"novastream/internal/usenetpool"

	"github.com/stretchr/testify/require"
)

// postedFile is one file of a release as posted: subject is its name in the
// NZB, yenc the name its articles carry (the same unless set).
type postedFile struct {
	subject string
	yenc    string
	data    []byte
}

// articlePool serves the articles of posted files.
type articlePool struct {
	mu       sync.Mutex
	articles map[string]article
	missing  map[string]bool // no provider has these
	failing  map[string]bool // these fail for a reason that may pass
	failNext map[string]int  // as do the next requests for these

	failingBody string // this article fails when read to the end
	bodyErr     error  // with this error
}

type article struct {
	name     string
	fileSize int64
	data     []byte
}

type articleReader struct {
	io.Reader
	headers usenetpool.YencHeaders
}

func (r *articleReader) Close() error { return nil }
func (r *articleReader) GetYencHeaders() (usenetpool.YencHeaders, error) {
	return r.headers, nil
}

func (p *articlePool) article(id string) (article, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failing[id] || p.failNext[id] > 0 {
		p.failNext[id]--
		return article{}, errors.New("connection reset by peer")
	}
	a, ok := p.articles[id]
	if !ok || p.missing[id] {
		return article{}, fmt.Errorf("article not found in any of the providers: %w", usenetpool.ErrArticleNotFoundInProviders)
	}
	return a, nil
}

// failBody makes an article fail when read to the end; "" ends that. Downloads
// of an earlier import may still be running.
func (p *articlePool) failBody(id string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failingBody, p.bodyErr = id, err
}

func (p *articlePool) BodyReader(_ context.Context, id string, _ []string) (usenetpool.ArticleBodyReader, error) {
	a, err := p.article(id)
	if err != nil {
		return nil, err
	}
	return &articleReader{Reader: bytes.NewReader(a.data), headers: usenetpool.YencHeaders{
		FileName: a.name, FileSize: a.fileSize, PartSize: int64(len(a.data)),
	}}, nil
}

func (p *articlePool) Body(_ context.Context, id string, w io.Writer, _ []string) (int64, error) {
	a, err := p.article(id)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	failing, bodyErr := id == p.failingBody, p.bodyErr
	p.mu.Unlock()
	if failing {
		return 0, bodyErr
	}
	n, err := w.Write(a.data)
	return int64(n), err
}

func (p *articlePool) GetMetricsSnapshot() usenetpool.PoolMetricsSnapshot {
	return usenetpool.PoolMetricsSnapshot{}
}
func (p *articlePool) Quit() {}

type articlePoolManager struct{ pool *articlePool }

// NewSeasonPackForTest posts a season pack with one RAR archive per episode and
// returns the pool that serves it, its NZB and the episodes. An article of
// episode broken is missing. It is for tests outside this package.
func NewSeasonPackForTest(t *testing.T, episodes, broken int, archiveName, innerName func(episode int) string) (pool.Manager, []byte, [][]byte) {
	var files []postedFile
	var payloads [][]byte
	for ep := 1; ep <= episodes; ep++ {
		payload := episodePayload(ep, 5000+ep)
		payloads = append(payloads, payload)
		files = append(files, posted(partNames(archiveName(ep), 3), rar5Volumes([]packedFile{{name: innerName(ep), data: payload}}, 3))...)
	}
	rig := newImportRig(t, files)
	if broken > 0 {
		rig.pool.missing[articleID(3*(broken-1), 0)] = true
	}
	return articlePoolManager{rig.pool}, rig.nzb, payloads
}

func (m articlePoolManager) GetPool() (usenetpool.Pool, error)              { return m.pool, nil }
func (m articlePoolManager) SetProviders([]usenetpool.ProviderConfig) error { return nil }
func (m articlePoolManager) ClearPool() error                               { return nil }
func (m articlePoolManager) HasPool() bool                                  { return true }
func (m articlePoolManager) AvailableConnections() int                      { return 40 }

// packedFile is a file inside an archive.
type packedFile struct {
	name       string
	data       []byte
	compressed bool // claims to be; the data is stored all the same
}

func splitPayload(payload []byte, n int) [][]byte {
	size := (len(payload) + n - 1) / n
	var out [][]byte
	for part := range slices.Chunk(payload, size) {
		out = append(out, part)
	}
	return out
}

// archivePiece is the part of a packed file that one volume holds.
type archivePiece struct {
	packedFile
	part          []byte
	before, after bool // the file goes on in the volume before or after
}

// splitFiles spreads files over n volumes, one file after the other.
func splitFiles(files []packedFile, n int) [][]archivePiece {
	total := 0
	for _, f := range files {
		total += len(f.data)
	}
	size := (total + n - 1) / n
	volumes := [][]archivePiece{nil}
	room := size
	for _, f := range files {
		for rest, first := f.data, true; len(rest) > 0; first = false {
			if room == 0 {
				volumes, room = append(volumes, nil), size
			}
			part := rest[:min(room, len(rest))]
			rest, room = rest[len(part):], room-len(part)
			last := len(volumes) - 1
			volumes[last] = append(volumes[last], archivePiece{f, part, !first, len(rest) > 0})
		}
	}
	return volumes
}

// rarVolumes stores files in a RAR archive of n volumes.
type rarVolumes func(files []packedFile, n int) [][]byte

func rar3Volumes(files []packedFile, n int) [][]byte {
	split := splitFiles(files, n)
	volumes := make([][]byte, len(split))
	for i, pieces := range split {
		mainFlags, endFlags := uint16(0x11), uint16(0) // volume, new numbering
		if i == 0 {
			mainFlags |= 0x100
		}
		if i < len(split)-1 {
			endFlags = 1
		}
		v := append([]byte("Rar!\x1a\x07\x00"), rar3Block(0x73, mainFlags, make([]byte, 6))...)
		for _, p := range pieces {
			header := make([]byte, 25)
			binary.LittleEndian.PutUint32(header, uint32(len(p.part)))
			binary.LittleEndian.PutUint32(header[4:], uint32(len(p.data)))
			header[8], header[17], header[18] = 3, 20, 0x30 // Unix, version, stored
			if p.compressed {
				header[17], header[18] = 29, 0x33
			}
			binary.LittleEndian.PutUint16(header[19:], uint16(len(p.name)))
			flags := uint16(0x8000)
			if p.before {
				flags |= 1
			}
			if p.after {
				flags |= 2
			}
			v = append(v, rar3Block(0x74, flags, append(header, p.name...))...)
			v = append(v, p.part...)
		}
		volumes[i] = append(v, rar3Block(0x7b, endFlags, nil)...)
	}
	return volumes
}

// rar5Block builds a header of numbers followed by a name.
func rar5Block(name string, fields ...uint64) []byte {
	var body []byte
	for _, f := range fields {
		body = binary.AppendUvarint(body, f)
	}
	body = append(body, name...)
	sized := append(binary.AppendUvarint(nil, uint64(len(body))), body...)
	return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(sized)), sized...)
}

func rar5Volumes(files []packedFile, n int) [][]byte {
	split := splitFiles(files, n)
	volumes := make([][]byte, len(split))
	for i, pieces := range split {
		v := []byte("Rar!\x1a\x07\x01\x00")
		if i == 0 {
			v = append(v, rar5Block("", 1, 0, 1)...) // main header of a volume
		} else {
			v = append(v, rar5Block("", 1, 0, 3, uint64(i))...)
		}
		for _, p := range pieces {
			flags, method := uint64(2), uint64(0)
			if p.before {
				flags |= 0x08
			}
			if p.after {
				flags |= 0x10
			}
			if p.compressed {
				method = 3 << 7
			}
			v = append(v, rar5Block(p.name, 2, flags, uint64(len(p.part)), 0, uint64(len(p.data)), 0, method, 1, uint64(len(p.name)))...)
			v = append(v, p.part...)
		}
		more := uint64(0)
		if i < len(split)-1 {
			more = 1
		}
		volumes[i] = append(v, rar5Block("", 5, 0, more)...)
	}
	return volumes
}

// sevenZipVolumes stores one file in a 7z archive cut into n volumes.
func sevenZipVolumes(name string, data []byte, n int) [][]byte {
	number := func(v int) []byte { // 7z number, long form
		return binary.LittleEndian.AppendUint64([]byte{0xff}, uint64(v))
	}
	header := []byte{0x01, 0x04, 0x06, 0x00, 0x01, 0x09} // header, streams, pack info: at 0, one stream
	header = append(header, number(len(data))...)
	header = append(header, 0x00, 0x07, 0x0b, 0x01, 0x00, 0x01, 0x01, 0x00, 0x0c) // one folder, copy coder
	header = append(header, number(len(data))...)
	header = append(header, 0x0a, 0x01)
	header = binary.LittleEndian.AppendUint32(header, crc32.ChecksumIEEE(data))
	header = append(header, 0x00, 0x00) // end of unpack info, end of streams
	names := []byte{0x00}
	for _, c := range name + "\x00" {
		names = binary.LittleEndian.AppendUint16(names, uint16(c))
	}
	header = append(header, 0x05, 0x01, 0x11) // files info: one file, names
	header = append(header, number(len(names))...)
	header = append(append(header, names...), 0x00, 0x00)

	start := binary.LittleEndian.AppendUint64(nil, uint64(len(data)))
	start = binary.LittleEndian.AppendUint64(start, uint64(len(header)))
	start = binary.LittleEndian.AppendUint32(start, crc32.ChecksumIEEE(header))
	archive := []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c, 0, 4}
	archive = binary.LittleEndian.AppendUint32(archive, crc32.ChecksumIEEE(start))
	archive = append(append(append(archive, start...), data...), header...)
	return splitPayload(archive, n)
}

func partNames(base string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s.part%02d.rar", base, i+1)
	}
	return names
}

func oldNames(base string, n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = base + ".rar"
		if i > 0 {
			names[i] = fmt.Sprintf("%s.r%02d", base, i-1)
		}
	}
	return names
}

func posted(names []string, volumes [][]byte) []postedFile {
	files := make([]postedFile, len(volumes))
	for i := range volumes {
		files[i] = postedFile{subject: names[i], data: volumes[i]}
	}
	return files
}

// episodePayload is different for every episode, so bytes of the wrong one show.
func episodePayload(episode, size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*7 + i/251 + episode*31)
	}
	return payload
}

func episodeName(episode int) string { return fmt.Sprintf("Show.S01E%02d.1080p.WEB-GRP", episode) }

type importRig struct {
	t    *testing.T
	pool *articlePool
	proc *Processor
	meta *metadata.MetadataService
	nzb  []byte

	retryable bool // of the last import
}

func (r *importRig) setPassword(password string) {
	r.nzb = bytes.Replace(r.nzb, []byte("<file "), []byte(`<head><meta type="password">`+password+`</meta></head><file `), 1)
}

func articleID(file, segment int) string { return fmt.Sprintf("f%d-s%d@test", file, segment) }

// newImportRig posts files, three articles each, and writes their NZB.
func newImportRig(t *testing.T, files []postedFile) *importRig {
	t.Helper()
	articles := &articlePool{articles: map[string]article{}, missing: map[string]bool{}, failing: map[string]bool{}, failNext: map[string]int{}}
	var nzb strings.Builder
	nzb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`)
	for i, f := range files {
		name := f.yenc
		if name == "" {
			name = f.subject
		}
		parts := splitPayload(f.data, 3)
		fmt.Fprintf(&nzb, `<file poster="p" date="1700000000" subject="%s"><groups><group>a.b.test</group></groups><segments>`,
			html.EscapeString(fmt.Sprintf(`"%s" yEnc (1/%d)`, f.subject, len(parts))))
		for s, part := range parts {
			id := articleID(i, s)
			articles.articles[id] = article{name: name, fileSize: int64(len(f.data)), data: part}
			fmt.Fprintf(&nzb, `<segment bytes="%d" number="%d">%s</segment>`, len(part)+20, s+1, id)
		}
		nzb.WriteString(`</segments></file>`)
	}
	nzb.WriteString(`</nzb>`)

	meta := metadata.NewMetadataService(t.TempDir())
	return &importRig{
		t: t, pool: articles, meta: meta, nzb: []byte(nzb.String()),
		proc: NewProcessor(meta, articlePoolManager{articles}, nil),
	}
}

func (r *importRig) importNZB() (string, error) {
	r.t.Helper()
	file := filepath.Join(r.t.TempDir(), "Show.S01.1080p.WEB-GRP.nzb")
	require.NoError(r.t, os.WriteFile(file, r.nzb, 0o644))
	storagePath, retryable, err := r.proc.importNzbFile(context.Background(), file, "")
	r.retryable = retryable
	return storagePath, err
}

// files returns every imported file with the bytes it would stream.
func (r *importRig) files(dir string) map[string][]byte {
	r.t.Helper()
	out := map[string][]byte{}
	names, err := r.meta.ListDirectory(dir)
	require.NoError(r.t, err)
	for _, name := range names {
		meta, err := r.meta.ReadFileMetadata(path.Join(dir, name))
		require.NoError(r.t, err)
		var data []byte
		for _, s := range meta.SegmentData {
			data = append(data, r.pool.articles[s.Id].data[s.StartOffset:s.EndOffset+1]...)
		}
		require.Equal(r.t, meta.FileSize, int64(len(data)), "size of %s", name)
		out[path.Join(dir, name)] = data
	}
	dirs, err := r.meta.ListSubdirectories(dir)
	require.NoError(r.t, err)
	for _, sub := range dirs {
		for name, data := range r.files(path.Join(dir, sub)) {
			out[name] = data
		}
	}
	return out
}

// requireEpisodes checks that the import holds exactly these episodes, whole.
func (r *importRig) requireEpisodes(dir string, want map[string][]byte) {
	r.t.Helper()
	got := map[string][]byte{}
	for name, data := range r.files(dir) {
		got[path.Base(name)] = data
	}
	for name := range want {
		require.Contains(r.t, got, name)
		require.True(r.t, bytes.Equal(want[name], got[name]), "%s holds other bytes than were posted", name)
	}
	require.Len(r.t, got, len(want))
}
