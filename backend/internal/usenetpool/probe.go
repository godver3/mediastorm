package usenetpool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	nntp "github.com/javi11/nntppool/v5"
)

// ProbeResult describes one article fetched for a health check.
type ProbeResult struct {
	// Provider is the id of the provider that delivered the article.
	Provider string
	// Headers are the article's yEnc headers; HasHeaders is false when the
	// article was not yEnc encoded.
	Headers    YencHeaders
	HasHeaders bool
	// Decoded is the number of decoded body bytes.
	Decoded int64
	// CRCMismatch reports a body that failed its yEnc CRC check.
	CRCMismatch bool
}

// Prober is implemented by pools that can run health probes.
type Prober interface {
	// Probe fetches one article in full and throws the body away, with the
	// same provider order and miss rules as Body. It returns
	// ErrArticleNotFoundInProviders only when every provider answered that
	// the article is missing; a provider that was down or failed leaves the
	// question open, and so does any other error.
	Probe(ctx context.Context, msgID string) (ProbeResult, error)
}

// Probe implements Prober. It reads the whole body rather than stopping
// after the yEnc headers: v5 drains a cancelled article of up to 1 MiB
// anyway to keep the connection in step, so stopping early saves nothing on
// the wire and would lose the size and CRC checks.
func (p *pool) Probe(ctx context.Context, msgID string) (ProbeResult, error) {
	var (
		mu  sync.Mutex
		res ProbeResult
	)
	hooks := &fetchHooks{
		onStart: func() {
			// Headers from an attempt that failed over are not this answer's.
			mu.Lock()
			res.Headers, res.HasHeaders = YencHeaders{}, false
			mu.Unlock()
		},
		onMeta: func(m nntp.YEncMeta) {
			mu.Lock()
			res.Headers, res.HasHeaders = yencHeaders(m), true
			mu.Unlock()
		},
		onDone: func(provider string, crcMismatch bool) {
			mu.Lock()
			res.Provider, res.CRCMismatch = provider, crcMismatch
			mu.Unlock()
		},
	}
	n, err := p.body(ctx, msgID, io.Discard, hooks)
	mu.Lock()
	defer mu.Unlock()
	res.Decoded = n
	var nf *notFoundError
	if errors.As(err, &nf) && nf.unavailable > 0 {
		return ProbeResult{}, fmt.Errorf("usenetpool: article %s missing on the providers asked, %d could not be asked", nf.id, nf.unavailable)
	}
	if err != nil {
		return ProbeResult{}, err
	}
	return res, nil
}
