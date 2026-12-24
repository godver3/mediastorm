package usenetpool

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nntp "github.com/javi11/nntppool/v5"
	"github.com/mnightingale/rapidyenc"
)

// These tests run the real nntppool v5 client against a small NNTP server,
// to pin down what the pool relies on: DATE answered with 111, yEnc decoding
// and headers, misses and failover between servers, connection limits, and
// that a request abandoned mid-article leaves the connection usable.

type article struct {
	data       []byte
	name       string
	part       int64
	total      int64
	offset     int64
	fileSize   int64
	corruptCRC bool
	// dropAfter closes the connection after this many encoded bytes.
	dropAfter int
	// splitTrailer sends the =yend line and the terminator in a later
	// write, after a pause.
	splitTrailer bool
	// reply, when set, is sent instead of the article and the connection
	// closed (e.g. "502 too many connections").
	reply string
	// hang never answers (until the test ends).
	hang bool
	// chunkDelay sends the article in 64 KiB pieces with this pause between.
	chunkDelay time.Duration
	// purged answers STAT with 223 and BODY with 430, as providers do for
	// articles taken down but still in their overview.
	purged bool
	// body, when set, is sent as the article's body as is ("\r\n" ended
	// lines); empty answers "222 body follows" with nothing in it.
	body  string
	empty bool
}

type nntpServer struct {
	t      *testing.T
	ln     net.Listener
	user   string
	pass   string
	mu     sync.Mutex
	arts   map[string]article
	hold   chan struct{} // when set, each BODY waits until it is closed
	served map[string]int

	inflight    atomic.Int32
	maxInflight atomic.Int32
	conns       atomic.Int32
	dates       atomic.Int32
	connsTotal  atomic.Int32 // connections ever accepted
	// silent accepts connections and never says anything.
	silent bool
	done   chan struct{}
}

func startServer(t *testing.T, ip string, configure ...func(*nntpServer)) *nntpServer {
	t.Helper()
	ln, err := net.Listen("tcp", ip+":0")
	if err != nil {
		t.Skipf("cannot listen on %s: %v", ip, err)
	}
	s := &nntpServer{t: t, ln: ln, arts: map[string]article{}, served: map[string]int{}, done: make(chan struct{})}
	for _, c := range configure {
		c(s)
	}
	var wg sync.WaitGroup
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		close(s.done)
		s.mu.Lock()
		if s.hold != nil {
			close(s.hold)
			s.hold = nil
		}
		s.mu.Unlock()
		wg.Wait()
	})
	return s
}

func (s *nntpServer) cfg(conns int) ProviderConfig {
	addr := s.ln.Addr().(*net.TCPAddr)
	return ProviderConfig{Host: addr.IP.String(), Port: addr.Port, MaxConnections: conns, Username: s.user, Password: s.pass}
}

func (s *nntpServer) add(id string, a article) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.arts[id] = a
}

func (s *nntpServer) servedCount(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.served[id]
}

func (s *nntpServer) serve(c net.Conn) {
	defer c.Close()
	s.connsTotal.Add(1)
	if s.silent {
		go func() { <-s.done; _ = c.Close() }()
		_, _ = io.Copy(io.Discard, c)
		return
	}
	s.conns.Add(1)
	defer s.conns.Add(-1)
	_, _ = c.Write([]byte("200 test server ready\r\n"))
	r := bufio.NewReader(c)
	authed := s.user == ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		verb, arg, _ := strings.Cut(cmd, " ")
		switch strings.ToUpper(verb) {
		case "DATE":
			s.dates.Add(1)
			_, _ = c.Write([]byte("111 20261210120000\r\n"))
		case "AUTHINFO":
			kind, val, _ := strings.Cut(arg, " ")
			switch strings.ToUpper(kind) {
			case "USER":
				_, _ = c.Write([]byte("381 password required\r\n"))
			case "PASS":
				if val == s.pass {
					authed = true
					_, _ = c.Write([]byte("281 ok\r\n"))
				} else {
					_, _ = c.Write([]byte("481 rejected\r\n"))
				}
			}
		case "STAT":
			s.mu.Lock()
			_, ok := s.arts[strings.Trim(arg, "<>")]
			s.mu.Unlock()
			if ok {
				_, _ = c.Write([]byte("223 0 " + arg + "\r\n"))
			} else {
				_, _ = c.Write([]byte("430 no such article\r\n"))
			}
		case "QUIT":
			_, _ = c.Write([]byte("205 bye\r\n"))
			return
		case "BODY":
			if !authed {
				_, _ = c.Write([]byte("480 authentication required\r\n"))
				continue
			}
			if !s.body(c, strings.Trim(arg, "<>")) {
				return
			}
		default:
			_, _ = c.Write([]byte("500 unknown command\r\n"))
		}
	}
}

var crcRE = regexp.MustCompile(`(pcrc32|crc32)=([0-9a-fA-F]{8})`)

// body answers one BODY; false closes the connection.
func (s *nntpServer) body(c net.Conn, id string) bool {
	n := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	for {
		m := s.maxInflight.Load()
		if n <= m || s.maxInflight.CompareAndSwap(m, n) {
			break
		}
	}
	s.mu.Lock()
	a, ok := s.arts[id]
	s.served[id]++
	hold := s.hold
	s.mu.Unlock()
	if hold != nil {
		<-hold
	}
	if !ok || a.purged {
		_, _ = c.Write([]byte("430 no such article\r\n"))
		return true
	}
	if a.hang {
		<-s.done
		return false
	}
	if a.reply != "" {
		_, _ = c.Write([]byte(a.reply + "\r\n"))
		return false
	}
	enc := []byte(a.body)
	if !a.empty && a.body == "" {
		enc = encodeYenc(s.t, a)
	}
	if a.corruptCRC {
		// Flip a bit of the CRC; 00000000 would not do, v5 reads it as "no
		// CRC given".
		enc = crcRE.ReplaceAllFunc(enc, func(m []byte) []byte {
			key, val, _ := bytes.Cut(m, []byte("="))
			v, _ := strconv.ParseUint(string(val), 16, 32)
			return fmt.Appendf(nil, "%s=%08x", key, uint32(v)^1)
		})
	}
	resp := append([]byte("222 0 <"+id+"> body\r\n"), enc...)
	resp = append(resp, ".\r\n"...)
	if a.dropAfter > 0 {
		_, _ = c.Write(resp[:a.dropAfter])
		return false
	}
	if a.chunkDelay > 0 {
		for len(resp) > 0 {
			k := min(64<<10, len(resp))
			if _, err := c.Write(resp[:k]); err != nil {
				return false
			}
			resp = resp[k:]
			select {
			case <-time.After(a.chunkDelay):
			case <-s.done:
				return false
			}
		}
		return true
	}
	if a.splitTrailer {
		cut := bytes.LastIndex(resp, []byte("\r\n=yend"))
		if _, err := c.Write(resp[:cut]); err != nil {
			return false
		}
		time.Sleep(30 * time.Millisecond)
		_, err := c.Write(resp[cut:])
		return err == nil
	}
	_, err := c.Write(resp)
	return err == nil
}

func encodeYenc(t *testing.T, a article) []byte {
	var buf bytes.Buffer
	meta := rapidyenc.Meta{FileName: a.name, FileSize: a.fileSize, PartNumber: a.part, TotalParts: a.total, Offset: a.offset, PartSize: int64(len(a.data))}
	if meta.FileSize == 0 {
		meta.FileSize = int64(len(a.data))
	}
	if meta.PartNumber == 0 {
		meta.PartNumber, meta.TotalParts = 1, 1
	}
	enc, err := rapidyenc.NewEncoder(&buf, meta)
	if err != nil {
		t.Fatalf("yEnc encoder: %v", err)
	}
	if _, err := enc.Write(a.data); err != nil {
		t.Fatalf("yEnc write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("yEnc close: %v", err)
	}
	return buf.Bytes()
}

func randomBytes(t *testing.T, n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	// Make sure the characters NNTP and yEnc must escape show up.
	copy(b, []byte(".\r\n=\x00\t "))
	return b
}

func newRealPool(t *testing.T, cfgs ...ProviderConfig) *pool {
	t.Helper()
	pl, err := New(Config{Providers: cfgs, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(pl.Quit)
	return pl.(*pool)
}

func TestV5DecodesYencAndAnswersDATEWith111(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	data := randomBytes(t, 700_000)
	s.add("art@test", article{data: data, name: "movie.mkv", part: 3, total: 10, offset: 1_400_000, fileSize: 7_000_000})
	p := newRealPool(t, s.cfg(2))

	if s.dates.Load() == 0 {
		t.Fatal("v5 did not ping with DATE")
	}
	if st := p.GetMetricsSnapshot().ProviderMetrics[p.providers[0].id].State; st != stateActive {
		t.Fatalf("state = %q: a 111 answer to DATE must count as alive", st)
	}

	var buf bytes.Buffer
	n, err := p.Body(context.Background(), "<art@test>", &buf, nil)
	if err != nil || n != int64(len(data)) || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("Body = %d, %v; body equal=%v", n, err, bytes.Equal(buf.Bytes(), data))
	}

	r, err := p.BodyReader(context.Background(), "art@test", nil)
	if err != nil {
		t.Fatalf("BodyReader: %v", err)
	}
	defer r.Close()
	h, err := r.GetYencHeaders()
	if err != nil {
		t.Fatalf("GetYencHeaders: %v", err)
	}
	want := YencHeaders{FileName: "movie.mkv", FileSize: 7_000_000, PartNumber: 3, TotalParts: 10, Offset: 1_400_000, PartSize: 700_000}
	if h != want {
		t.Fatalf("headers = %+v, want %+v", h, want)
	}
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("reader body equal=%v err=%v", bytes.Equal(got, data), err)
	}
}

func TestV5MissingFailsOverToNextServer(t *testing.T) {
	s1 := startServer(t, "127.0.0.1")
	s2 := startServer(t, "127.0.0.2")
	data := randomBytes(t, 50_000)
	s2.add("only-on-2", article{data: data, name: "x"})
	p := newRealPool(t, s1.cfg(1), s2.cfg(1))

	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "only-on-2", &buf, nil); err != nil || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("Body = %v, equal=%v", err, bytes.Equal(buf.Bytes(), data))
	}
	if s1.servedCount("only-on-2") != 1 || s2.servedCount("only-on-2") != 1 {
		t.Fatalf("served s1=%d s2=%d", s1.servedCount("only-on-2"), s2.servedCount("only-on-2"))
	}

	_, err := p.Body(context.Background(), "nowhere", io.Discard, nil)
	if !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("err = %v, want not found in providers", err)
	}
	if _, err := p.BodyReader(context.Background(), "nowhere", nil); !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("BodyReader err = %v", err)
	}
	if !strings.Contains(err.Error(), "not found in any") {
		t.Fatalf("err = %q: the importer matches this text", err)
	}
}

// "222 body follows" with no data in it is not a delivery: the next server is
// asked, and an article that only comes back empty is reported as not found,
// marked as empty.
func TestV5EmptyArticleIsAMiss(t *testing.T) {
	s1 := startServer(t, "127.0.0.1")
	s2 := startServer(t, "127.0.0.2")
	data := randomBytes(t, 40_000)
	s1.add("elsewhere", article{empty: true})
	s2.add("elsewhere", article{data: data, name: "a.bin"})
	s1.add("nowhere", article{empty: true})
	s1.add("text", article{body: "This article was removed.\r\n"})
	s1.add("header only", article{body: "=ybegin part=1 total=2 line=128 size=200 name=a.bin\r\n=ypart begin=1 end=100\r\n=yend size=0 part=1\r\n"})
	s1.add("ok", article{data: data, name: "a.bin"})
	p := newRealPool(t, s1.cfg(1), s2.cfg(1))
	ctx := context.Background()

	var buf bytes.Buffer
	n, err := p.Body(ctx, "elsewhere", &buf, nil)
	if err != nil || n != int64(len(data)) || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("Body = %d, %v; want the article from the second server", n, err)
	}
	for _, id := range []string{"nowhere", "text", "header only"} {
		n, err := p.Body(ctx, id, io.Discard, nil)
		if n != 0 || !errors.Is(err, ErrArticleEmpty) || !errors.Is(err, ErrArticleNotFoundInProviders) {
			t.Fatalf("Body(%q) = %d, %v; want empty and not found", id, n, err)
		}
		if s2.servedCount(id) != 1 {
			t.Fatalf("second server asked %d times for %q, want once", s2.servedCount(id), id)
		}
		if r, err := p.BodyReader(ctx, id, nil); err == nil {
			// The headers may arrive before the pool knows that nothing follows.
			_, err = io.ReadAll(r)
			_ = r.Close()
			if !errors.Is(err, ErrArticleNotFoundInProviders) {
				t.Fatalf("BodyReader(%q) read to %v, want not found", id, err)
			}
		} else if !errors.Is(err, ErrArticleNotFoundInProviders) {
			t.Fatalf("BodyReader(%q) = %v, want not found", id, err)
		}
		if _, err := p.Probe(ctx, id); !errors.Is(err, ErrArticleNotFoundInProviders) {
			t.Fatalf("Probe(%q) = %v, want not found", id, err)
		}
	}
	// The connection is still in step.
	if n, err := p.Body(ctx, "ok", io.Discard, nil); err != nil || n != int64(len(data)) {
		t.Fatalf("Body after empty articles = %d, %v", n, err)
	}
}

func TestV5AuthInfo(t *testing.T) {
	s := startServer(t, "127.0.0.1", func(s *nntpServer) { s.user, s.pass = "user", "secret" })
	s.add("a", article{data: []byte("authed"), name: "a"})
	p := newRealPool(t, s.cfg(1))
	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "a", &buf, nil); err != nil || buf.String() != "authed" {
		t.Fatalf("Body = %v, %q", err, buf.String())
	}
}

// A request abandoned mid-article (reader gone, context cancelled) must not
// leave the rest of that article on the connection for the next request.
func TestV5AbandonedArticleLeavesConnectionInSync(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	big := randomBytes(t, 2_000_000)
	small := randomBytes(t, 30_000)
	s.add("big", article{data: big, name: "big"})
	s.add("small", article{data: small, name: "small"})
	p := newRealPool(t, s.cfg(1)) // one connection: every request reuses it

	for round := range 3 {
		w := &failAfterWriter{limit: 100_000}
		n, err := p.Body(context.Background(), "big", w, nil)
		if !errors.Is(err, errReaderGone) || n != 100_000 {
			t.Fatalf("round %d: writer failure = %d, %v", round, n, err)
		}
		var buf bytes.Buffer
		if _, err := p.Body(context.Background(), "small", &buf, nil); err != nil || !bytes.Equal(buf.Bytes(), small) {
			t.Fatalf("round %d: next article after an abandoned one = %v, equal=%v", round, err, bytes.Equal(buf.Bytes(), small))
		}

		ctx, cancel := context.WithCancel(context.Background())
		cw := &cancelAfterWriter{limit: 200_000, cancel: cancel}
		_, err = p.Body(ctx, "big", cw, nil)
		cancel()
		if err == nil {
			t.Fatalf("round %d: cancelled request reported success", round)
		}
		buf.Reset()
		if _, err := p.Body(context.Background(), "small", &buf, nil); err != nil || !bytes.Equal(buf.Bytes(), small) {
			t.Fatalf("round %d: next article after a cancelled one = %v, equal=%v", round, err, bytes.Equal(buf.Bytes(), small))
		}

		r, err := p.BodyReader(context.Background(), "big", nil)
		if err != nil {
			t.Fatalf("round %d: BodyReader: %v", round, err)
		}
		if _, err := io.ReadFull(r, make([]byte, 10_000)); err != nil {
			t.Fatalf("round %d: read: %v", round, err)
		}
		r.Close()
		buf.Reset()
		if _, err := p.Body(context.Background(), "small", &buf, nil); err != nil || !bytes.Equal(buf.Bytes(), small) {
			t.Fatalf("round %d: next article after a closed reader = %v, equal=%v", round, err, bytes.Equal(buf.Bytes(), small))
		}
	}
}

type cancelAfterWriter struct {
	limit  int
	n      int
	cancel context.CancelFunc
}

func (w *cancelAfterWriter) Write(b []byte) (int, error) {
	w.n += len(b)
	if w.n >= w.limit {
		w.cancel()
	}
	return len(b), nil
}

func TestV5CRCMismatchStillDelivers(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	data := randomBytes(t, 20_000)
	s.add("bad", article{data: data, name: "bad", corruptCRC: true})
	s2 := startServer(t, "127.0.0.2")
	s2.add("bad", article{data: data, name: "bad"})
	var logs lockedBuffer
	pl, err := New(Config{Providers: []ProviderConfig{s.cfg(1), s2.cfg(1)}, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pl.Quit)
	p := pl.(*pool)

	var buf bytes.Buffer
	n, err := p.Body(context.Background(), "bad", &buf, nil)
	if err != nil || n != int64(len(data)) || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("Body = %d, %v", n, err)
	}
	if s2.servedCount("bad") != 0 {
		t.Fatal("asked another server after the bytes were streamed")
	}
	if !strings.Contains(logs.String(), "failed its yEnc CRC check") {
		t.Fatalf("CRC mismatch not noticed; log:\n%s", logs.String())
	}
}

func TestV5ConnectionDroppedMidArticle(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	data := randomBytes(t, 400_000)
	s.add("drop", article{data: data, name: "drop", dropAfter: 150_000})
	s.add("fine", article{data: []byte("fine"), name: "fine"})
	s2 := startServer(t, "127.0.0.2")
	s2.add("drop", article{data: data, name: "drop"})
	p := newRealPool(t, s.cfg(1), s2.cfg(1))

	var buf bytes.Buffer
	n, err := p.Body(context.Background(), "drop", &buf, nil)
	if err == nil {
		t.Fatal("a truncated article reported success")
	}
	// A bare io.EOF would tell a reader that the article ended there.
	if err == io.EOF {
		t.Fatal("a truncated article reported as a bare io.EOF")
	}
	if n > 0 && s2.servedCount("drop") != 0 {
		t.Fatal("asked another server after bytes reached the writer")
	}
	if int64(buf.Len()) != n {
		t.Fatalf("reported %d bytes, writer got %d", n, buf.Len())
	}
	// The pool reconnects.
	buf.Reset()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.Body(ctx, "fine", &buf, nil); err != nil || buf.String() != "fine" {
		t.Fatalf("after a dropped connection = %v, %q", err, buf.String())
	}
}

func TestV5NeverExceedsConnectionLimit(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	s.mu.Lock()
	s.hold = make(chan struct{})
	s.mu.Unlock()
	for i := range 12 {
		s.add("a"+strconv.Itoa(i), article{data: randomBytes(t, 10_000), name: "a"})
	}
	p := newRealPool(t, s.cfg(3))

	var wg sync.WaitGroup
	var failed atomic.Int32
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.Body(context.Background(), "a"+strconv.Itoa(i), io.Discard, nil); err != nil {
				failed.Add(1)
			}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.inflight.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := s.inflight.Load(); got != 3 {
		t.Fatalf("requests on the server = %d, want exactly the 3 connections", got)
	}
	if got := p.GetMetricsSnapshot().ProviderMetrics[p.providers[0].id].ActiveConnections; got != 3 {
		t.Fatalf("active connections = %d, want 3", got)
	}
	s.mu.Lock()
	h := s.hold
	s.hold = nil
	s.mu.Unlock()
	close(h)
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d requests failed while waiting for a connection", failed.Load())
	}
	if m := s.maxInflight.Load(); m > 3 {
		t.Fatalf("server saw %d requests at once on a 3-connection account", m)
	}
	if c := s.conns.Load(); c > 3 {
		t.Fatalf("%d connections open on a 3-connection account", c)
	}
}

// The v2 fork's decoder stopped at "\r\n=y" and left the rest of the =yend
// line and the terminator on the connection when they arrived in a later
// read, so the next BODY on that connection failed.
func TestV5TrailerInLaterReadKeepsConnectionInSync(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	data := randomBytes(t, 200_000)
	s.add("split", article{data: data, name: "split", splitTrailer: true})
	p := newRealPool(t, s.cfg(1))
	for i := range 5 {
		var buf bytes.Buffer
		n, err := p.Body(context.Background(), "split", &buf, nil)
		if err != nil || n != int64(len(data)) || !bytes.Equal(buf.Bytes(), data) {
			t.Fatalf("fetch %d over one connection = %d, %v", i, n, err)
		}
	}
	if c := s.conns.Load(); c != 1 {
		t.Fatalf("%d connections: one was dropped instead of reused", c)
	}
}

func quietPool(t *testing.T, cfgs ...ProviderConfig) *pool {
	t.Helper()
	return newRealPool(t, cfgs...)
}

func TestV5NewReturnsWhenServerNeverGreets(t *testing.T) {
	orig := handshakeTimeout
	handshakeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { handshakeTimeout = orig })
	silent := startServer(t, "127.0.0.1", func(s *nntpServer) { s.silent = true })
	good := startServer(t, "127.0.0.2")
	good.add("a", article{data: []byte("hello"), name: "a"})

	done := make(chan *pool, 1)
	go func() {
		pl, err := New(Config{Providers: []ProviderConfig{silent.cfg(2), good.cfg(2)}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Errorf("New: %v", err)
			done <- nil
			return
		}
		done <- pl.(*pool)
	}()
	var p *pool
	select {
	case p = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("New blocked on a server that never greets")
	}
	if p == nil {
		return
	}
	defer p.Quit()
	if got := p.GetMetricsSnapshot().ProviderMetrics[p.providers[0].id].State; got != stateOffline {
		t.Fatalf("silent provider state = %q, want offline", got)
	}
	// The silent provider is out of rotation: the article comes from the
	// other one at once.
	start := time.Now()
	var buf bytes.Buffer
	if _, err := p.Body(context.Background(), "a", &buf, nil); err != nil || buf.String() != "hello" {
		t.Fatalf("Body = %q, %v", buf.String(), err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Body took %s", d)
	}
	quit := make(chan struct{})
	go func() { p.Quit(); close(quit) }()
	select {
	case <-quit:
	case <-time.After(5 * time.Second):
		t.Fatal("Quit blocked")
	}
}

func TestV5DeadAccountDoesNotHideAMiss(t *testing.T) {
	a := startServer(t, "127.0.0.1")
	b := startServer(t, "127.0.0.2", func(s *nntpServer) { s.user, s.pass = "user", "secret" })
	bad := b.cfg(2)
	bad.Password = "expired"
	p := quietPool(t, a.cfg(2), bad)
	for i := range 3 {
		_, err := p.Body(context.Background(), "gone", io.Discard, nil)
		if !errors.Is(err, ErrArticleNotFoundInProviders) {
			t.Fatalf("request %d: err = %v, want not found", i, err)
		}
	}
	if got := p.GetMetricsSnapshot().ProviderMetrics[p.providers[1].id].State; got != stateOffline {
		t.Fatalf("dead account state = %q, want offline", got)
	}
}

func TestV5BadLoginIsNotRetriedWhileIdle(t *testing.T) {
	s := startServer(t, "127.0.0.1", func(s *nntpServer) { s.user, s.pass = "user", "secret" })
	cfg := s.cfg(4)
	cfg.Password = "wrong"
	quietPool(t, cfg)
	before := s.connsTotal.Load()
	time.Sleep(3 * time.Second)
	if n := s.connsTotal.Load() - before; n > 0 {
		t.Fatalf("%d logins in 3 s of idling with a wrong password", n)
	}
}

func TestV5502MovesRequestsToTheNextProvider(t *testing.T) {
	a := startServer(t, "127.0.0.1")
	b := startServer(t, "127.0.0.2")
	a.add("bad", article{reply: "502 too many connections"})
	for _, s := range []*nntpServer{a, b} {
		s.add("good", article{data: []byte("good"), name: "g"})
	}
	p := quietPool(t, a.cfg(2), b.cfg(2))
	_, _ = p.Body(context.Background(), "bad", io.Discard, nil)
	for i := range 3 {
		start := time.Now()
		var buf bytes.Buffer
		if _, err := p.Body(context.Background(), "good", &buf, nil); err != nil || buf.String() != "good" {
			t.Fatalf("request %d after a 502: %q, %v", i, buf.String(), err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("request %d after a 502 took %s", i, d)
		}
	}
	// v5 adds the provider back after reconnectDelay; the pool uses it
	// again once it answers.
	time.Sleep(reconnectDelay + minDownTime + time.Second)
	served := a.servedCount("good")
	for range 3 {
		if _, err := p.Body(context.Background(), "good", io.Discard, nil); err != nil {
			t.Fatal(err)
		}
	}
	if a.servedCount("good") == served {
		t.Fatal("the provider that sent a 502 never came back")
	}
}

func TestV5SilentProviderFailsOverQuickly(t *testing.T) {
	a := startServer(t, "127.0.0.1")
	b := startServer(t, "127.0.0.2")
	a.add("x", article{hang: true})
	b.add("x", article{data: []byte("hello"), name: "x"})
	p := quietPool(t, a.cfg(2), b.cfg(2))
	for i := range 3 {
		// A caller with the usenet reader's 3 s budget still gets it.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		var buf bytes.Buffer
		_, err := p.Body(ctx, "x", &buf, nil)
		cancel()
		if err != nil || buf.String() != "hello" {
			t.Fatalf("try %d: %q, %v", i, buf.String(), err)
		}
	}
}

func TestV5SlotHeldWhileACancelledBodyDrains(t *testing.T) {
	a := startServer(t, "127.0.0.1")
	b := startServer(t, "127.0.0.2")
	a.add("big", article{data: randomBytes(t, 900_000), name: "big", chunkDelay: 300 * time.Millisecond})
	for _, s := range []*nntpServer{a, b} {
		s.add("small", article{data: []byte("small"), name: "s"})
	}
	p := quietPool(t, a.cfg(1), b.cfg(1))
	ctx, cancel := context.WithCancel(context.Background())
	_, _ = p.Body(ctx, "big", &cancelAfterWriter{limit: 50_000, cancel: cancel}, nil)
	cancel()
	// a's only connection is still draining "big": "small" must not queue
	// behind it.
	start := time.Now()
	if _, err := p.Body(context.Background(), "small", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("next request waited %s behind a drain", d)
	}
	if b.servedCount("small") != 1 {
		t.Fatal("next request did not go to the free provider")
	}
}

func TestV5AbandonedSmallArticleIsDrainedNotReconnected(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	s.add("art", article{data: randomBytes(t, 700_000), name: "a"})
	s.add("small", article{data: []byte("ok"), name: "s"})
	p := quietPool(t, s.cfg(1))
	if _, err := p.Body(context.Background(), "small", io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	before := s.connsTotal.Load()
	for range 3 {
		_, _ = p.Body(context.Background(), "art", &failAfterWriter{limit: 100_000}, nil)
		var buf bytes.Buffer
		if _, err := p.Body(context.Background(), "small", &buf, nil); err != nil || buf.String() != "ok" {
			t.Fatalf("after an abandoned article: %q, %v", buf.String(), err)
		}
	}
	if n := s.connsTotal.Load() - before; n != 0 {
		t.Fatalf("%d new connections: the abandoned body was not drained", n)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A provider whose connects are slow (TCP connects sometimes take seconds)
// fails over while it dials, but is not counted as silent: it stays in
// rotation, and its connection is there for the next request.
func TestV5SlowDialFailsOverWithoutTakingProviderDown(t *testing.T) {
	a := startServer(t, "127.0.0.1")
	b := startServer(t, "127.0.0.2")
	for _, s := range []*nntpServer{a, b} {
		s.add("x", article{data: []byte("hello"), name: "x"})
	}
	slowHost := a.cfg(1).Host
	var slow atomic.Bool
	orig := newClient
	newClient = func(ctx context.Context, pv nntp.Provider) (fetcher, error) {
		if strings.HasPrefix(pv.Host, slowHost) {
			f := pv.Factory
			pv.Factory = func(ctx context.Context) (net.Conn, error) {
				if slow.Load() {
					time.Sleep(firstByteTimeout + time.Second)
				}
				return f(ctx)
			}
		}
		return orig(ctx, pv)
	}
	t.Cleanup(func() { newClient = orig })
	p := quietPool(t, a.cfg(1), b.cfg(1))
	slow.Store(true)

	for i := range 3 {
		var buf bytes.Buffer
		if _, err := p.Body(context.Background(), "x", &buf, nil); err != nil || buf.String() != "hello" {
			t.Fatalf("try %d: %q, %v", i, buf.String(), err)
		}
	}
	m := p.GetMetricsSnapshot().ProviderMetrics[p.providers[0].id]
	if m.State == stateOffline || m.TotalErrors != 0 {
		t.Fatalf("slow-dialling provider: state %q, %d errors; want it kept in rotation", m.State, m.TotalErrors)
	}
}

// A caller that gives up while v5 is still dialling (a health probe cancels
// its siblings once one sample decides) does not count against a provider
// that has no failover partner, so a burst of cancelled probes cannot take it
// down.
func TestV5CancelledDuringSlowDialIsNotAFailure(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	s.add("x", article{data: []byte("hello"), name: "x"})
	orig := newClient
	newClient = func(ctx context.Context, pv nntp.Provider) (fetcher, error) {
		f := pv.Factory
		pv.Factory = func(ctx context.Context) (net.Conn, error) {
			time.Sleep(firstByteTimeout + time.Second)
			return f(ctx)
		}
		return orig(ctx, pv)
	}
	t.Cleanup(func() { newClient = orig })
	p := quietPool(t, s.cfg(4))

	ctx, cancel := context.WithTimeout(context.Background(), firstByteTimeout+200*time.Millisecond)
	defer cancel()
	if _, err := p.Body(ctx, "x", io.Discard, nil); err == nil {
		t.Fatal("Body succeeded although the caller gave up before the dial finished")
	}
	m := p.GetMetricsSnapshot().ProviderMetrics[p.providers[0].id]
	if m.TotalErrors != 0 {
		t.Fatalf("provider still dialling when the caller gave up: %d errors, want 0", m.TotalErrors)
	}
}

// Two connections per provider stay open without traffic, as with the v2
// pool, so a request after a pause does not wait for a dial and login.
func TestV5KeepsWarmConnections(t *testing.T) {
	s := startServer(t, "127.0.0.1")
	p := quietPool(t, s.cfg(4))
	deadline := time.Now().Add(3 * time.Second)
	for {
		open := p.GetMetricsSnapshot().ProviderMetrics[p.providers[0].id].OpenConnections
		if open == warmConnections {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("open connections without traffic = %d, want %d", open, warmConnections)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Failed logins back off exponentially instead of v5's redial every second.
func TestV5BadLoginBacksOff(t *testing.T) {
	origMin, origMax := minLoginBackoff, maxLoginBackoff
	minLoginBackoff, maxLoginBackoff = 100*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { minLoginBackoff, maxLoginBackoff = origMin, origMax })
	s := startServer(t, "127.0.0.1", func(s *nntpServer) { s.user, s.pass = "user", "secret" })
	cfg := s.cfg(4)
	cfg.Password = "wrong"
	quietPool(t, cfg)
	time.Sleep(2 * time.Second)
	// Two warm slots share one guard: waits of 100, 200, 400, 400 ms...
	// give well under 20 logins in 2 s; v5's 1 s redial with no backoff
	// would also stay low, so check the guard grew to its cap as well.
	if n := s.connsTotal.Load(); n == 0 || n > 20 {
		t.Fatalf("%d logins in 2 s with a wrong password", n)
	}
}

func TestLoginGuardBackoff(t *testing.T) {
	var g loginGuard
	if d := g.backoff(); d != 0 {
		t.Fatalf("no failures: backoff %s", d)
	}
	want := []time.Duration{minLoginBackoff, 2 * minLoginBackoff, 4 * minLoginBackoff}
	for i, w := range want {
		g.failed()
		if d := g.backoff(); d != w {
			t.Fatalf("after %d failures: backoff %s, want %s", i+1, d, w)
		}
	}
	for range 40 {
		g.failed()
	}
	if d := g.backoff(); d != maxLoginBackoff {
		t.Fatalf("many failures: backoff %s, want the cap %s", d, maxLoginBackoff)
	}
	g.succeeded()
	if d := g.backoff(); d != 0 {
		t.Fatalf("after a login: backoff %s, want 0", d)
	}
}

func TestV5ProbeReadsTheBody(t *testing.T) {
	s1 := startServer(t, "127.0.0.1")
	s2 := startServer(t, "127.0.0.2")
	data := randomBytes(t, 40_000)
	// Provider 1 still lists the article (STAT 223) but its body is gone;
	// provider 2 has it, with a bad CRC.
	s1.add("seg", article{data: data, name: "movie.mkv", purged: true})
	s2.add("seg", article{data: data, name: "movie.mkv", part: 3, total: 9, offset: 80_000, fileSize: 360_000, corruptCRC: true})
	s1.add("gone", article{data: data, name: "movie.mkv", purged: true})
	p := newRealPool(t, s1.cfg(1), s2.cfg(1))

	res, err := p.Probe(context.Background(), "seg")
	if err != nil {
		t.Fatal(err)
	}
	want := YencHeaders{FileName: "movie.mkv", FileSize: 360_000, PartNumber: 3, TotalParts: 9, Offset: 80_000, PartSize: int64(len(data))}
	if !res.HasHeaders || res.Headers != want || res.Decoded != int64(len(data)) || !res.CRCMismatch || res.Provider != p.providers[1].id {
		t.Fatalf("Probe = %+v, want headers %+v, %d bytes, CRC mismatch, from the second provider", res, want, len(data))
	}
	if s1.servedCount("seg") != 1 {
		t.Fatalf("first provider asked %d times, want once (BODY, not STAT)", s1.servedCount("seg"))
	}

	if _, err := p.Probe(context.Background(), "gone"); !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("Probe of a purged article = %v, want not found", err)
	}
}
