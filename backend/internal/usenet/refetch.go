package usenet

import (
	"context"
	"errors"
	"fmt"

	"novastream/internal/usenetpool"
)

// errSegmentStoppedArriving goes with errRequiredSegmentNoProgress when the
// provider went silent after it had sent a part of the article.
var errSegmentStoppedArriving = errors.New("usenet segment stopped arriving")

// maxSegmentRefetches is how often an article is fetched again while it is read.
const maxSegmentRefetches = 2

// brokeOff reports whether reading s failed with err for a reason that says
// nothing about the article: the connection was lost, or the provider could not
// be reached. Fetching it again may work.
func (b *usenetReader) brokeOff(s *segment, err error) bool {
	if errors.Is(err, context.Canceled) || b.ctx.Err() != nil {
		return false
	}
	if errors.Is(err, errRequiredSegmentNoProgress) && !errors.Is(err, errSegmentStoppedArriving) {
		// It was tried again already, each time without a byte.
		return false
	}
	if errors.Is(err, usenetpool.ErrArticleNotFoundInProviders) {
		// After a first failure of another kind this only says that the other
		// providers do not have it: the one that may could not be asked again.
		return (s.refetches > 0 || s.BytesRead() > 0) &&
			errors.Is(err, usenetpool.ErrProviderUnavailable) && !errors.Is(err, usenetpool.ErrArticleEmpty)
	}
	return true
}

// brokenOffError ends a read whose article could not be fetched to its end. The
// cause is often an io.EOF, which callers would take for the end of the file, so it
// is part of the text only.
func brokenOffError(cause error) error {
	return fmt.Errorf("usenet article broke off: %v", cause)
}

// fetchAgain downloads the article of s once more, so that reading goes on where it
// broke off. The first download only tries again while nothing has arrived, and may
// have failed long before s was needed.
func (b *usenetReader) fetchAgain(s *segment, err error) bool {
	if s.refetches >= maxSegmentRefetches {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	w := s.refetch()
	if w == nil {
		return false
	}
	s.refetches++
	b.log.Warn("usenet article broke off, fetching it again",
		"reader_id", b.id,
		"segment_id", s.Id,
		"bytes_read", s.BytesRead(),
		"refetch", s.refetches,
		"error", err,
	)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		_, err := b.fetchRequiredSegmentBody(b.ctx, b.cp, s.Id, w, s.groups, s)
		_ = w.CloseWithError(err)
	}()
	return true
}
