package usenetpool

import (
	"context"
	"errors"
	"io"
	"sync"

	nntp "github.com/javi11/nntppool/v5"
)

// YencHeaders are an article's yEnc =ybegin/=ypart values.
type YencHeaders struct {
	FileName   string
	FileSize   int64
	PartNumber int64
	TotalParts int64
	Offset     int64 // 0-based start of the part in the file
	PartSize   int64
}

// ArticleBodyReader streams an article's decoded body.
type ArticleBodyReader interface {
	io.ReadCloser
	// GetYencHeaders returns the article's yEnc headers; an error when the
	// article is not yEnc encoded.
	GetYencHeaders() (YencHeaders, error)
}

// ErrNoYencHeaders is returned by GetYencHeaders for an article that is not
// yEnc encoded.
var ErrNoYencHeaders = errors.New("usenetpool: article has no yEnc headers")

func yencHeaders(m nntp.YEncMeta) YencHeaders {
	// v5 already turns =ypart begin (1-based) into a 0-based PartBegin.
	h := YencHeaders{FileName: m.FileName, FileSize: m.FileSize, PartNumber: m.Part, TotalParts: m.Total, Offset: m.PartBegin, PartSize: m.PartSize}
	if h.PartSize <= 0 && m.Part <= 1 && m.Total <= 1 {
		// A single-part article without =ypart is the whole file.
		h.PartSize = m.FileSize
	}
	return h
}

type bodyReader struct {
	pr     *io.PipeReader
	cancel context.CancelFunc

	headers YencHeaders
	hasMeta bool
	done    chan struct{}
	err     error // the fetch's result, valid once done is closed

	closeOnce sync.Once
}

// BodyReader implements Pool. It starts the fetch and returns once the
// article's yEnc headers arrived, its first bytes did, or the fetch failed,
// so a missing article is reported here and not on the first Read.
func (p *pool) BodyReader(ctx context.Context, msgID string, _ []string) (ArticleBodyReader, error) {
	fetchCtx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	r := &bodyReader{pr: pr, cancel: cancel, done: make(chan struct{})}

	var once sync.Once
	ready := make(chan struct{})
	signal := func() { once.Do(func() { close(ready) }) }
	var meta nntp.YEncMeta
	var metaMu sync.Mutex
	gotMeta := false

	w := writerFunc(func(b []byte) (int, error) {
		signal()
		return pw.Write(b)
	})
	go func() {
		_, err := p.body(fetchCtx, msgID, w, &fetchHooks{onMeta: func(m nntp.YEncMeta) {
			metaMu.Lock()
			meta, gotMeta = m, true
			metaMu.Unlock()
			signal()
		}})
		r.err = err
		if err == nil {
			err = io.EOF
		}
		_ = pw.CloseWithError(err)
		close(r.done)
		signal()
	}()

	select {
	case <-ready:
	case <-ctx.Done():
		r.Close()
		return nil, ctx.Err()
	}
	metaMu.Lock()
	r.headers, r.hasMeta = yencHeaders(meta), gotMeta
	metaMu.Unlock()
	select {
	case <-r.done:
		if r.err != nil {
			r.Close()
			return nil, r.err
		}
	default:
	}
	return r, nil
}

func (r *bodyReader) Read(b []byte) (int, error) { return r.pr.Read(b) }

// Close stops the fetch; v5 reads the rest of the article off the connection
// (or closes it when more than 1 MiB is left).
func (r *bodyReader) Close() error {
	r.closeOnce.Do(func() {
		r.cancel()
		_ = r.pr.Close()
	})
	return nil
}

func (r *bodyReader) GetYencHeaders() (YencHeaders, error) {
	if !r.hasMeta {
		return YencHeaders{}, ErrNoYencHeaders
	}
	return r.headers, nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
