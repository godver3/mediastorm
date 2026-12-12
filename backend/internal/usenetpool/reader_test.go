package usenetpool

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	nntp "github.com/javi11/nntppool/v5"
)

func TestBodyReaderHeadersAndBody(t *testing.T) {
	a := &fakeClient{fetch: func(_ context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		r.OnMeta(nntp.YEncMeta{FileName: "f.mkv", FileSize: 3000, Part: 2, Total: 3, PartBegin: 1000, PartSize: 1000})
		n, err := r.Writer.Write([]byte("payload"))
		return &nntp.ArticleBody{BytesDecoded: n}, err
	}}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})

	r, err := p.BodyReader(context.Background(), "id", nil)
	if err != nil {
		t.Fatalf("BodyReader: %v", err)
	}
	defer r.Close()
	h, err := r.GetYencHeaders()
	if err != nil {
		t.Fatalf("GetYencHeaders: %v", err)
	}
	want := YencHeaders{FileName: "f.mkv", FileSize: 3000, PartNumber: 2, TotalParts: 3, Offset: 1000, PartSize: 1000}
	if h != want {
		t.Fatalf("headers = %+v, want %+v", h, want)
	}
	body, err := io.ReadAll(r)
	if err != nil || string(body) != "payload" {
		t.Fatalf("body = %q, %v", body, err)
	}
}

func TestBodyReaderSinglePartWithoutPartSize(t *testing.T) {
	a := &fakeClient{fetch: func(_ context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		r.OnMeta(nntp.YEncMeta{FileName: "small.nfo", FileSize: 42})
		_, _ = r.Writer.Write(make([]byte, 42))
		return &nntp.ArticleBody{BytesDecoded: 42}, nil
	}}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})
	r, err := p.BodyReader(context.Background(), "id", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if h, _ := r.GetYencHeaders(); h.PartSize != 42 || h.Offset != 0 {
		t.Fatalf("headers = %+v, want the whole file as the part", h)
	}
}

func TestBodyReaderReportsMissingUpFront(t *testing.T) {
	a := &fakeClient{fetch: missing}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})
	r, err := p.BodyReader(context.Background(), "id", nil)
	if r != nil || !errors.Is(err, ErrArticleNotFoundInProviders) {
		t.Fatalf("BodyReader = %v, %v; want no reader and not found", r, err)
	}
}

func TestBodyReaderWithoutYenc(t *testing.T) {
	a := &fakeClient{fetch: deliver("plain text article")}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})
	r, err := p.BodyReader(context.Background(), "id", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.GetYencHeaders(); !errors.Is(err, ErrNoYencHeaders) {
		t.Fatalf("err = %v", err)
	}
	if b, _ := io.ReadAll(r); string(b) != "plain text article" {
		t.Fatalf("body = %q", b)
	}
}

func TestBodyReaderCloseStopsFetchAndFreesSlot(t *testing.T) {
	stopped := make(chan struct{})
	a := &fakeClient{fetch: func(ctx context.Context, r nntp.Req) (*nntp.ArticleBody, error) {
		if r.MessageID == "second" {
			return deliver("ok")(ctx, r)
		}
		r.OnMeta(nntp.YEncMeta{FileName: "f", FileSize: 1 << 30, PartSize: 1 << 20, Part: 1, Total: 1024})
		for ctx.Err() == nil {
			if _, err := r.Writer.Write(make([]byte, 4096)); err != nil {
				break
			}
		}
		close(stopped)
		return nil, ctx.Err()
	}}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})

	r, err := p.BodyReader(context.Background(), "first", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.GetYencHeaders(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	r.Close()
	r.Close() // idempotent
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("closing the reader did not stop the fetch")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var out = &collect{}
	if _, err := p.Body(ctx, "second", out, nil); err != nil || string(out.b) != "ok" {
		t.Fatalf("next request on the freed slot = %v, %q", err, out.b)
	}
}

func TestBodyReaderContextCancelledWhileWaiting(t *testing.T) {
	block := make(chan struct{})
	a := &fakeClient{fetch: func(ctx context.Context, _ nntp.Req) (*nntp.ArticleBody, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}}
	p := newTestPool(t, []ProviderConfig{prov("a", 1)}, []*fakeClient{a})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	r, err := p.BodyReader(ctx, "id", nil)
	if r != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("BodyReader = %v, %v", r, err)
	}
	close(block)
}

type collect struct{ b []byte }

func (c *collect) Write(p []byte) (int, error) {
	c.b = append(c.b, p...)
	return len(p), nil
}
