package plexbridge

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// Notifications. Apps listen on a websocket (or an event stream) to refresh
// what they show. Everyone hears of the own profile's changes only: of titles
// that changed on every server that shows the profile, of playbacks on the one
// they run on.

type events struct {
	mu      sync.Mutex
	subs    map[*listener]bool
	watches map[watchKey]*watched // recordings_watch.go
}

type listener struct {
	server  *Server
	profile string
	out     chan notice
}

type notice struct {
	kind string
	body []byte // the notification without its envelope's size
}

func newEvents() *events { return &events{subs: map[*listener]bool{}} }

func (e *events) listen(server *Server, profile string) (*listener, func()) {
	l := &listener{server: server, profile: profile, out: make(chan notice, 64)}
	e.mu.Lock()
	e.subs[l] = true
	e.mu.Unlock()
	return l, func() {
		e.mu.Lock()
		delete(e.subs, l)
		e.mu.Unlock()
	}
}

// tell sends a notification to the profile's listeners, on one server or (nil)
// on all. A listener that does not keep up misses it: every notification only
// says that something can be read anew.
func (e *events) tell(server *Server, profile, kind, list string, entry map[string]any) {
	body, err := json.Marshal(map[string]any{"type": kind, "size": 1, list: []any{entry}})
	if err != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for l := range e.subs {
		if l.profile == profile && (server == nil || l.server == server) {
			select {
			case l.out <- notice{kind, body}:
			default:
			}
		}
	}
}

// playing announces a playback's state.
func (e *events) playing(s *Server, p *play) {
	p.mu.Lock()
	it, state, offset, c, tuned := p.item, p.state, p.offset, p.caller, p.live
	p.mu.Unlock()
	num := text(s.ids.num(it.ID))
	key := "/library/metadata/" + num
	if tuned != nil {
		num, key = text(s.ids.brief("live:"+tuned.id)), tuned.key()
	}
	e.tell(s, c.Profile.ID, "playing", "PlaySessionStateNotification", map[string]any{
		"sessionKey": text(p.number), "clientIdentifier": c.DeviceID, "guid": "", "ratingKey": num, "url": "", "key": key,
		"viewOffset": offset, "state": state,
	})
}

// changed announces that a title can be read anew.
func (e *events) changed(s *Server, r *http.Request, guid string) {
	it, err := s.item(r, guid)
	if err != nil {
		return
	}
	kind := map[string]int{dto.KindSeries: 2, dto.KindSeason: 3, dto.KindEpisode: 4}[it.Type]
	if kind == 0 {
		kind = 1
	}
	e.tell(nil, who(r).Profile.ID, "timeline", "TimelineEntry", map[string]any{
		"identifier": libraryID, "sectionID": text(s.sectionOf(r, s.sections(r), it).num), "itemID": text(s.ids.num(guid)), "type": kind, "title": it.Name,
		"state": 5, "updatedAt": time.Now().Unix(),
	})
}

// handleRefresh is "Refresh metadata": mediastorm does that by itself, so the
// title is only announced.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	guid, ok := s.guid(pathVar(r, "id"))
	if !ok {
		fail(w, http.StatusNotFound)
		return
	}
	s.events.changed(s, r, guid)
	done(w)
}

const socketGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func (s *Server) handleSocket(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Sec-WebSocket-Key")
	hj, ok := w.(http.Hijacker)
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || key == "" || !ok {
		fail(w, http.StatusBadRequest)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	sum := sha1.Sum([]byte(key + socketGUID))
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(sum[:]))
	if rw.Flush() != nil {
		return
	}
	l, leave := s.events.listen(s, who(r).Profile.ID)
	defer leave()
	defer s.watchRecordings(r)()
	pongs, gone := make(chan []byte, 4), make(chan struct{})
	go func() { // reads pings and the end; apps send nothing else
		defer close(gone)
		for {
			op, body, err := readFrame(rw.Reader)
			if err != nil || op == 8 {
				return
			}
			if op == 9 {
				select {
				case pongs <- body:
				default:
				}
			}
		}
	}()
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		var frame []byte
		select {
		case <-gone:
			return
		case <-s.quit:
			return
		case body := <-pongs:
			frame = frameOf(10, body)
		case <-ping.C:
			// The socket would outlive a token that was signed out.
			if c, ok := s.authenticate(r); !ok || c.Profile.ID != who(r).Profile.ID {
				return
			}
			frame = frameOf(9, nil)
		case n := <-l.out:
			frame = frameOf(1, append(append([]byte(`{"NotificationContainer":`), n.body...), '}'))
		}
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Write(frame); err != nil {
			return
		}
	}
}

func frameOf(op byte, body []byte) []byte {
	out := []byte{0x80 | op}
	switch n := len(body); {
	case n < 126:
		out = append(out, byte(n))
	case n < 1<<16:
		out = binary.BigEndian.AppendUint16(append(out, 126), uint16(n))
	default:
		out = binary.BigEndian.AppendUint64(append(out, 127), uint64(n))
	}
	return append(out, body...)
}

// readFrame reads one client frame (clients mask theirs).
func readFrame(in *bufio.Reader) (op byte, body []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(in, h[:]); err != nil {
		return 0, nil, err
	}
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		_, err = io.ReadFull(in, b[:])
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		_, err = io.ReadFull(in, b[:])
		n = binary.BigEndian.Uint64(b[:])
	}
	if err != nil {
		return 0, nil, err
	}
	if n > 1<<20 {
		return 0, nil, fmt.Errorf("frame of %d bytes", n)
	}
	var mask [4]byte
	if h[1]&0x80 != 0 {
		if _, err = io.ReadFull(in, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	body = make([]byte, n)
	if _, err = io.ReadFull(in, body); err != nil {
		return 0, nil, err
	}
	for i := range body {
		body[i] ^= mask[i%4]
	}
	return h[0] & 0x0f, body, nil
}

// handleEventStream is the same for clients that use server-sent events.
func (s *Server) handleEventStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError)
		return
	}
	l, leave := s.events.listen(s, who(r).Profile.ID)
	defer leave()
	defer s.watchRecordings(r)()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.quit:
			return
		case <-ping.C:
			if c, ok := s.authenticate(r); !ok || c.Profile.ID != who(r).Profile.ID {
				return
			}
			fmt.Fprint(w, "event: ping\ndata: {}\n\n")
		case n := <-l.out:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", n.kind, n.body)
		}
		flusher.Flush()
	}
}
