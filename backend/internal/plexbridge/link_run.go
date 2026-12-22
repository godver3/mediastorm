package plexbridge

import (
	"bufio"
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ---- the work while linked

func (l *link) start() {
	if l.linked() {
		l.startWork()
	}
}

func (l *link) startWork() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopped {
		return
	}
	if l.cancel != nil {
		l.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = cancel
	l.work.Add(2)
	go func() {
		defer l.work.Done()
		l.run(ctx)
	}()
	go func() {
		defer l.work.Done()
		l.listen(ctx)
	}()
}

func (l *link) stop() {
	l.mu.Lock()
	l.stopped = true
	l.end()
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
	if l.pin != nil {
		l.pin.cancel()
		l.pin = nil
	}
	l.mu.Unlock()
	l.work.Wait()
}

func (l *link) run(ctx context.Context) {
	for {
		l.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-l.poke:
		case <-time.After(30 * time.Second):
		}
	}
}

// backoff spaces the attempts of something that fails: a minute, then twice
// as long each time.
type backoff struct {
	until time.Time
	wait  time.Duration
}

func (b *backoff) fail() {
	b.wait = min(max(2*b.wait, time.Minute), 32*time.Minute)
	b.until = time.Now().Add(b.wait)
}
func (b *backoff) waiting() bool { return time.Now().Before(b.until) }

// refusals is how often in a row plex.tv has to refuse the server's token
// until the bridge believes that the link has ended. Nobody gets in by it then:
// what is known of the users can no longer be checked.
const refusals = 2

func (l *link) tick(ctx context.Context) {
	l.mu.Lock()
	token, synced := l.st.ServerToken, l.st.Synced
	askOwner := (l.refused > 0 || time.Since(l.ownerAt) > 6*time.Hour) && !l.asking.waiting()
	l.mu.Unlock()
	if token == "" || ctx.Err() != nil {
		return
	}
	if askOwner {
		l.askOwner(ctx, token)
	}
	l.mu.Lock()
	refused, waiting := l.refused > 0, l.asking.waiting()
	l.mu.Unlock()
	if refused {
		return
	}
	// Publishing first: plex.tv answers the list of users only for a
	// server that has sent servers.xml.
	l.publish(ctx, token)
	if time.Since(synced) > 30*time.Minute && !waiting {
		err := l.sync(ctx)
		l.mu.Lock()
		if err != nil {
			l.asking.fail()
		} else {
			l.asking = backoff{}
		}
		l.mu.Unlock()
	}
	l.renewCert(ctx, token)
}

// askOwner asks plex.tv for the owner's details, and so whether the link holds.
func (l *link) askOwner(ctx context.Context, token string) {
	u, err := l.tv.user(ctx, token, true)
	if ctx.Err() != nil {
		return
	}
	l.mu.Lock()
	if l.st.ServerToken != token {
		l.mu.Unlock()
		return
	}
	switch {
	case err == nil:
		if l.refused > 0 {
			l.refused, l.lastErr = 0, ""
		}
		l.st.OwnerName, l.st.Subscription, l.ownerAt, l.asking = u.name(), u.Subscription.Active, time.Now(), backoff{}
		l.saveLocked()
	case status(err) == http.StatusUnauthorized:
		l.refused++
		l.asking.fail()
	default:
		l.asking.fail()
	}
	refused := l.refused > 0
	l.mu.Unlock()
	if refused {
		l.fail("plex.tv no longer accepts the server: unlink it and link it again")
	}
}

// publish tells plex.tv the addresses at once when they change, else hourly.
func (l *link) publish(ctx context.Context, token string) {
	uris := l.s.publishURIs()
	https := l.cert.Load() != nil
	l.mu.Lock()
	same := slices.Equal(uris, l.published) && time.Since(l.pubAt) < time.Hour
	waiting := l.pubs.waiting()
	l.mu.Unlock()
	if same || waiting {
		return
	}
	err := l.tv.publish(ctx, token, uris, https)
	l.mu.Lock()
	if l.st.ServerToken != token {
		l.mu.Unlock()
		return
	}
	if err != nil {
		l.pubs.fail()
		l.mu.Unlock()
		l.fail("not published at plex.tv: %v", err)
		return
	}
	l.published, l.pubAt, l.pubs = uris, time.Now(), backoff{}
	l.mu.Unlock()
	// Libraries for the sharing pages at plex.tv; not needed to connect.
	if err := l.tv.servers(ctx, token, l.s.serverEntry(uris)); err != nil {
		log.Printf("[plex-bridge] libraries not sent to plex.tv: %v", err)
	}
	list, err := l.tv.resources(ctx, token)
	listed := err == nil && slices.ContainsFunc(list, func(r tvResource) bool { return r.Identifier == l.tv.machine })
	l.mu.Lock()
	if l.st.ServerToken != token {
		l.mu.Unlock()
		return
	}
	l.listed = listed
	if listed {
		l.lastErr = ""
	}
	l.mu.Unlock()
	log.Printf("[plex-bridge] published at plex.tv: %s", strings.Join(uris, ", "))
}

// listen holds the event stream open: plex.tv shows the server as present
// while it is, and tells through it what changed.
func (l *link) listen(ctx context.Context) {
	wait := 5 * time.Second
	for ctx.Err() == nil {
		l.mu.Lock()
		token, owner := l.st.ServerToken, l.st.OwnerID
		l.mu.Unlock()
		if token == "" {
			return
		}
		began := time.Now()
		if err := l.stream(ctx, token, owner); err != nil && ctx.Err() == nil {
			log.Printf("[plex-bridge] plex.tv event stream: %v", err)
		}
		if time.Since(began) > time.Minute {
			wait = 5 * time.Second // it was up: no outage to back off from
		}
		l.present.Store(false)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, 2*time.Minute)
	}
}

func (l *link) stream(ctx context.Context, token string, owner int64) error {
	hosts, err := l.tv.pubsubHosts(ctx, token)
	if err != nil {
		return err
	}
	if len(hosts) == 0 {
		return errors.New("no event hosts")
	}
	host := hosts[0]
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.tv.eventURL(host, owner, token), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	res, err := l.tv.events.Do(req)
	if err != nil {
		return hideQuery(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return readError(res)
	}
	l.present.Store(true)
	// Silence for five minutes means a dead connection.
	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Minute):
			return errors.New("silent for five minutes")
		case line, ok := <-lines:
			if !ok {
				return errors.New("closed by plex.tv")
			}
			if data, found := strings.CutPrefix(line, "data:"); found {
				l.event(ctx, strings.TrimSpace(data))
			}
		}
	}
}

func (l *link) event(ctx context.Context, msg string) {
	switch {
	case strings.Contains(msg, "refreshCertificate"):
		l.mu.Lock()
		l.certWant = "expiring"
		l.mu.Unlock()
		l.wake()
	case strings.Contains(msg, "notifyResetToken"):
		l.mu.Lock()
		token := l.st.ServerToken
		l.mu.Unlock()
		l.askOwner(ctx, token)
	case strings.Contains(msg, "notifySharingChange"), strings.Contains(msg, "notifyHomeChange"), strings.Contains(msg, "notifyAccountChange"):
		go func() { _ = l.sync(ctx) }()
	}
}

// ---- addresses

var cgnatNet = netip.MustParsePrefix("100.64.0.0/10")

// publishURIs are the addresses published at plex.tv: the configured ones,
// else every private IPv4 address of the host with the bridge's port. They are
// the same for all servers, which share the port.
func (s *Server) publishURIs() []string {
	var out []string
	for _, u := range s.settings().PublishURLs {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
			out = append(out, u)
		}
	}
	if len(out) > 0 {
		return out
	}
	addrs, _ := net.InterfaceAddrs()
	port := strconv.Itoa(s.port())
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		// plex.tv refuses the whole list for a CGNAT (Tailscale) address.
		if ip.Is4() && ip.IsPrivate() && !cgnatNet.Contains(ip) {
			out = append(out, "http://"+net.JoinHostPort(ip.String(), port))
		}
	}
	slices.Sort(out)
	return out
}

// serverEntry describes the server and the owner's libraries for servers.xml.
func (s *Server) serverEntry(uris []string) tvServer {
	srv := tvServer{Name: s.name(), Port: s.port(), Version: Version, Machine: s.machineID}
	for _, u := range uris {
		if p, err := url.Parse(u); err == nil {
			srv.Local = append(srv.Local, p.Hostname())
			if n, err := strconv.Atoi(p.Port()); err == nil && n > 0 {
				srv.Port = n // the port apps reach, not the one listened on
			}
		}
	}
	if r, ok := s.ownerRequest(); ok {
		for _, sec := range s.sections(r) {
			srv.Sections = append(srv.Sections, tvSection{Key: text(sec.num), Type: sec.kind, Title: sec.title, UUID: sec.uuid(), Language: "en-US"})
		}
	}
	return srv
}

// ownerRequest is a request as the owner's profile, for work without a
// client.
func (s *Server) ownerRequest() (*http.Request, bool) {
	if s.link == nil {
		return nil, false
	}
	s.link.mu.Lock()
	owner := s.link.st.OwnerID
	s.link.mu.Unlock()
	c, ok := s.callerFor(linkMember{ID: owner, Owner: true})
	if !ok {
		return nil, false
	}
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	return r.WithContext(context.WithValue(s.link.life, callerKey{}, c)), true
}
