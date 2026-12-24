package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"

	"novastream/services/streaming"
)

// pipeReopenProgress is how much an opened source has to deliver for the next
// failure to count as a new one.
const pipeReopenProgress = 1 << 20

// pipeReopenPause is the wait before the first attempt to open a failed source
// again. It grows with each further one.
var pipeReopenPause = 2 * time.Second

// errPastEnd is the answer of a source that ends before the byte asked for.
var errPastEnd = errors.New("the source ends earlier")

// pipeSource reads the source of a session that has neither a direct URL nor
// the local WebDAV. FFmpeg gets it through a pipe, where a failed read looks
// like the end of the film. So the source is opened again at the byte that was
// reached, and FFmpeg goes on without noticing.
type pipeSource struct {
	tr       *transcodeRun
	ctx      context.Context // of the run, and until FFmpeg exits
	stop     context.CancelFunc
	resp     *streaming.Response
	body     io.Reader
	position int64 // in the file
	end      int64 // the file's size, or 0

	broken    error // the failure of the open source
	attempts  int   // to open it again, since it last delivered
	delivered int64 // since it was opened
	gaveUp    bool
	fed       chan struct{} // closed when feed has ended
}

func newPipeSource(tr *transcodeRun, resp *streaming.Response, offset int64) *pipeSource {
	p := &pipeSource{tr: tr, position: offset}
	p.ctx, p.stop = context.WithCancel(tr.ctx)
	if resp.ContentLength > 0 {
		p.end = offset + resp.ContentLength
	}
	p.use(resp)
	return p
}

// use reads on from a response. Its read errors (missing articles) are recorded
// as for a direct stream.
func (p *pipeSource) use(resp *streaming.Response) {
	p.resp, p.broken, p.delivered = resp, nil, 0
	p.body = p.tr.m.sourceMonitor(p.tr.session).wrap(resp.Body, nil, p.position)
}

func (p *pipeSource) Read(buf []byte) (int, error) {
	for {
		if p.broken != nil {
			if p.end > 0 && p.position >= p.end {
				return 0, io.EOF
			}
			if err := p.broken; !p.reopen() {
				if errors.Is(p.broken, errPastEnd) {
					p.end = p.position
					return 0, io.EOF
				}
				return 0, err
			}
		}
		n, err := p.body.Read(buf)
		p.position += int64(n)
		if p.delivered += int64(n); p.delivered >= pipeReopenProgress {
			p.attempts = 0
		}
		if err == io.EOF && p.position < p.end && (p.delivered > 0 || !p.nearEnd()) {
			// Cut off, or the size is wrong. In that case the next one ends at once.
			err = io.ErrUnexpectedEOF
		}
		if err == nil || err == io.EOF {
			return n, err
		}
		p.broken = err
		if n > 0 {
			return n, nil
		}
	}
}

// nearEnd reports whether the source may be over here although it was said to be
// larger. Of a film no more than a hundredth goes unnoticed that way.
func (p *pipeSource) nearEnd() bool {
	return p.position > 0 && (p.end-p.position)*100 <= p.end
}

// reopen opens a failed source where it broke off. It reports false once the
// attempts are used up, the source turns out to be over or the run is to end.
func (p *pipeSource) reopen() bool {
	if p.gaveUp {
		return false
	}
	_ = p.resp.Close() // a provider may limit how many are open
	session := p.tr.session
	waiting := &sourceHealthReader{} // for the session this is a read that takes long
	session.sourceRead.begin(waiting)
	defer session.sourceRead.end(waiting)
	for p.attempts < hlsMaxRecoveryAttempts {
		p.attempts++
		pause := time.Duration(p.attempts) * pipeReopenPause
		log.Printf("[hls] session %s: source failed at byte %d: %v; opening it again in %v (attempt %d/%d)",
			session.ID, p.position, p.broken, pause, p.attempts, hlsMaxRecoveryAttempts)
		select {
		case <-p.ctx.Done():
			return false
		case <-time.After(pause):
		}
		resp, err := p.open()
		if err == nil {
			p.use(resp)
			return true
		}
		if p.ctx.Err() != nil {
			return false
		}
		p.broken = err
		if errors.Is(err, errPastEnd) {
			return false
		}
		p.tr.m.sourceMonitor(session).readFailed(err)
	}
	log.Printf("[hls] session %s: source stays unavailable after %d attempts: %v", session.ID, p.attempts, p.broken)
	// A restart cancels this run and clears the note under the same lock.
	session.mu.Lock()
	if p.ctx.Err() == nil {
		p.gaveUp = true
		session.sourceHealth.recoveryExhausted = true
	}
	session.mu.Unlock()
	return false
}

func (p *pipeSource) open() (*streaming.Response, error) {
	req := streaming.Request{Path: p.tr.session.Path, Method: http.MethodGet}
	if p.position > 0 {
		req.RangeHeader = fmt.Sprintf("bytes=%d-", p.position)
	}
	resp, err := p.tr.m.streamer.Stream(p.ctx, req)
	if err != nil {
		return nil, err
	}
	if resp.Status == http.StatusRequestedRangeNotSatisfiable && p.nearEnd() {
		_ = resp.Close()
		return nil, errPastEnd
	}
	if err := p.tr.checkPipeResponse(resp); err != nil {
		_ = resp.Close()
		return nil, err
	}
	start := p.position
	if at, ok := parseContentRangeStart(resp.Headers.Get("Content-Range")); ok {
		start = at
	} else if resp.Status != http.StatusPartialContent {
		start = 0
	}
	if start != p.position {
		_ = resp.Close()
		return nil, fmt.Errorf("asked for byte %d of the source, got %d", p.position, start)
	}
	return resp, nil
}

// checkPipeResponse refuses an answer that is not the film. Some sources pass
// on what their server says, such as an error page.
func (tr *transcodeRun) checkPipeResponse(resp *streaming.Response) error {
	tr.m.sourceMonitor(tr.session).upstreamStatus(resp.Status)
	if resp.Body == nil || resp.Status >= http.StatusMultipleChoices {
		return fmt.Errorf("the source answered with status %d", resp.Status)
	}
	return nil
}

// feed copies input, which reads from p, to FFmpeg. It is not left to exec.Cmd,
// whose Wait would only return after a source that is being opened again.
func (p *pipeSource) feed(stdin io.WriteCloser, input io.Reader) {
	p.fed = make(chan struct{})
	go func() {
		defer close(p.fed)
		_, _ = io.Copy(stdin, input)
		_ = stdin.Close()
	}()
}

// finish ends feed once FFmpeg has exited, with the result of cmd.Wait. FFmpeg
// takes a source that is gone for one that has ended.
func (p *pipeSource) finish(exit error) error {
	p.stop()
	<-p.fed
	if exit == nil && p.gaveUp {
		return p.broken
	}
	return exit
}

// Close is not for use while feed is at work.
func (p *pipeSource) Close() error {
	p.stop()
	return p.resp.Close()
}

// sourceGone reports that the run ended because its piped source did.
func (tr *transcodeRun) sourceGone() bool { return tr.pipe != nil && tr.pipe.gaveUp }
