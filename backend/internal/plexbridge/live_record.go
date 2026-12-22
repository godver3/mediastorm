package plexbridge

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// What is recorded of a tuned channel: the core's playlist, read with every
// request of the app, and a new stream when the core's has ended.

// liveEnded is the header the core marks the playlist of a stream with that
// nothing goes on with: it still lists the last segments.
const liveEnded = "X-Live-Ended"

// refresh reads what is recorded. A stream that ended meanwhile is started
// anew: one the core no longer has (after a long pause), one that never had a
// picture and one that broke for good, once the app has seen the rest of it.
func (s *Server) refresh(r *http.Request, l *live) error {
	l.touch()
	select {
	case l.reading <- struct{}{}:
		defer func() { <-l.reading }()
	case <-r.Context().Done():
		return r.Context().Err()
	}
	id, _, file := l.core()
	res := s.load(r, l.stream, file)
	switch res.Code {
	case http.StatusNotFound, http.StatusGone:
		if err := s.retune(r, l, ""); err != nil {
			return err
		}
	case http.StatusBadGateway:
		if err := s.retune(r, l, id); err != nil {
			return err
		}
	case http.StatusOK:
		l.note(res.Body.String(), time.Now())
		if res.Header().Get(liveEnded) == "" || s.watching(l, time.Now()) || !l.mayRetune(time.Now()) {
			return nil
		}
		if err := s.retune(r, l, id); err != nil {
			return err
		}
	default:
		return coreError(max(res.Code, 500))
	}
	_, _, file = l.core()
	if res = s.load(r, l.stream, file); res.Code != http.StatusOK {
		return coreError(max(res.Code, 500))
	}
	l.note(res.Body.String(), time.Now())
	return nil
}

// watching reports whether the app still has something to see of a stream that
// ended, or is paused in it. It is asked each time the ended stream is read.
func (s *Server) watching(l *live, now time.Time) bool {
	p := s.plays.match(l.caller, l.plays)
	if p == nil {
		return false
	}
	p.mu.Lock()
	state, begin, at := p.state, p.begin, seconds(float64(p.offset)/1000)
	p.mu.Unlock()
	if state == "" { // it has not said yet where it is
		at = now.Sub(begin.at)
	}
	_, _, to := l.recorded()
	switch {
	case begin.set:
		at += seconds(begin.start)
	case begin.wanted >= 0:
		at = seconds(begin.wanted)
	default:
		at = seconds(to)
	}
	rest := seconds(to-liveDelay) - at
	l.mu.Lock()
	defer l.mu.Unlock()
	if state == "paused" || l.seenBy.IsZero() || at < l.seenAt {
		l.seenBy = now.Add(rest)
	}
	l.seenAt = at
	// By the clock as well: not every app counts its time from the beginning.
	return state == "paused" || rest > 0 && now.Before(l.seenBy)

}

// mayRetune reports whether it is time to try a new stream: at once, then
// after ever longer waits, until a picture comes.
func (l *live) mayRetune(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return !now.Before(l.retry)
}

// retune starts the core's stream anew. ended is the core's play session to
// end first, or it would hand the same one out again.
func (s *Server) retune(r *http.Request, l *live, ended string) error {
	now := time.Now()
	if !l.mayRetune(now) {
		return coreError(http.StatusServiceUnavailable)
	}
	l.mu.Lock()
	l.retry = now.Add(min(2*time.Second<<min(l.tries, 4), 30*time.Second))
	l.tries++
	l.cut, l.first, l.seenBy = len(l.list) > 0, 0, time.Time{}
	l.run++
	l.mu.Unlock()
	s.endCore(r, l.stream, ended)
	err := s.receive(r, l)
	l.mu.Lock()
	over := l.over
	l.mu.Unlock()
	if over { // the app left meanwhile
		id, _, _ := l.core()
		s.endCore(r, l.stream, id)
		return coreError(http.StatusNotFound)
	}
	return err
}

// note takes over the core's playlist.
func (l *live) note(playlist string, now time.Time) {
	if !strings.Contains(playlist, "#EXTINF:") {
		return // nothing yet
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	known := map[int]piece{}
	end, last, cuts := 0.0, -1, 0
	for _, p := range l.list {
		known[p.number], end, last, cuts = p, p.end(), p.number, p.cuts
	}
	newest := last
	// A new stream ends now, and may begin with what the old one had already:
	// the source's DVR window.
	from := now.Sub(l.began).Seconds() - length(playlist)
	var list []piece
	number := 0 // the core's
	next := piece{}
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			number, _ = strconv.Atoi(line[len("#EXT-X-MEDIA-SEQUENCE:"):])
		case line == "#EXT-X-DISCONTINUITY":
			next.discontinued = true
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(line[len("#EXTINF:"):], ",")
			next.dur, _ = strconv.ParseFloat(value, 64)
		case line == "" || line[0] == '#':
		default:
			n := number
			number++
			if l.cut && from+next.dur <= end+0.1 || !l.cut && n < l.first {
				from += next.dur
				next = piece{}
				continue
			}
			file, _, _ := strings.Cut(line, "?")
			next.file = file[strings.LastIndexByte(file, '/')+1:]
			begins := l.cut
			if begins {
				l.cut, l.first, l.shift = false, n, last+1-n
			}
			next.number = l.shift + n
			if old, ok := known[next.number]; ok {
				next.start, next.discontinued, next.cuts = old.start, old.discontinued, old.cuts
			} else {
				next.start = end
				if begins {
					next.start, next.discontinued = max(end, from), true
				} else if last >= 0 && next.number > last+1 { // gone before anyone looked
					next.start += float64(next.number-last-1) * next.dur
				}
				if next.discontinued {
					cuts++
				}
				next.cuts = cuts
			}
			end, last = next.end(), next.number
			list = append(list, next)
			next = piece{}
		}
	}
	if len(list) == 0 {
		return
	}
	if last > newest {
		l.tries = 0
	}
	l.list = list
	// The newest picture is not from the future, which says when the recording
	// began at the latest. The estimate gets better with every look.
	if began := now.Add(-seconds(end)); l.began.IsZero() || began.Before(l.began) {
		l.began = began
	}
}

// length adds up a playlist's segments, in seconds.
func length(playlist string) (sum float64) {
	for _, line := range strings.Split(playlist, "\n") {
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			value, _, _ = strings.Cut(value, ",")
			n, _ := strconv.ParseFloat(value, 64)
			sum += n
		}
	}
	return sum
}
