package plexbridge

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
)

// tvFake is a small plex.tv: one owner (1, token "acct-owner"), a member
// (2, "acct-member", access token "access-member") and a stranger (3).
type tvFake struct {
	t  *testing.T
	mu sync.Mutex
	// state
	approved, linked, down bool
	server                 string // server token
	published              []string
	https                  string
	serversBody            string
	csrs, deletes, userAsk int
	links                  int  // the server's name changes with each
	lists                  int  // access_tokens requests
	limited                bool // certificate requests get 429
	signing                bool // plex.tv takes its time to sign
	garbage                bool // the download is no certificate
	noMember               bool // the member is no longer shared with
	pubsub                 string
	cert                   []byte
	events                 chan string
	caKey                  *rsa.PrivateKey
	ca                     *x509.Certificate
	caPEM                  []byte
	srv                    *httptest.Server
}

func newTVFake(t *testing.T) *tvFake {
	f := &tvFake{t: t, events: make(chan string, 4)}
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(1, 0, 0), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	f.ca, _ = x509.ParseCertificate(der)
	f.caKey, f.caPEM = key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

const fakeHash = "0123456789abcdef0123456789abcdef"

func (f *tvFake) hash() string {
	if f.links > 1 {
		return fmt.Sprintf("%032x", f.links)
	}
	return fakeHash
}

func (f *tvFake) subject() []byte {
	key, _ := rsa.GenerateKey(rand.Reader, 1024)
	der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "*." + f.hash() + ".plex.direct"}}, key)
	r, _ := x509.ParseCertificateRequest(der)
	return r.RawSubject
}

func (f *tvFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	tok := r.Header.Get("X-Plex-Token")
	if tok == "" {
		tok = r.URL.Query().Get("auth_token")
	}
	if tok == "" {
		tok = r.URL.Query().Get("X-Plex-Token")
	}
	isServer := f.linked && tok == f.server
	path := r.URL.Path
	deny := func() { http.Error(w, `{"errors":[{"code":1001,"message":"no"}]}`, http.StatusUnauthorized) }
	switch {
	case r.Method == http.MethodPost && path == "/api/v2/pins":
		fmt.Fprint(w, `{"id":7,"code":"pincode","expiresIn":1800}`)
	case path == "/api/v2/pins/7":
		if f.approved {
			fmt.Fprint(w, `{"id":7,"code":"pincode","authToken":"acct-owner"}`)
		} else {
			fmt.Fprint(w, `{"id":7,"code":"pincode","authToken":null}`)
		}
	case path == "/api/v2/user":
		f.userAsk++
		switch {
		case tok == "acct-owner" || isServer:
			fmt.Fprint(w, `{"id":1,"uuid":"u1","username":"owner","subscription":{"active":true}}`)
		case tok == "acct-member":
			fmt.Fprint(w, `{"id":2,"uuid":"u2","username":"member"}`)
		case tok == "acct-stranger":
			fmt.Fprint(w, `{"id":3,"uuid":"u3","username":"stranger"}`)
		default:
			deny()
		}
	case path == "/api/claim/token.json" && tok == "acct-owner":
		fmt.Fprint(w, `{"token":"claim-abc"}`)
	case path == "/api/claim/exchange":
		if r.URL.Query().Get("token") != "claim-abc" || r.Header.Get("X-Plex-Provides") != "server" || r.Header.Get("X-Plex-Client-Identifier") == "" {
			deny()
			return
		}
		f.linked, f.server = true, "server-token"
		f.links++
		fmt.Fprint(w, `<user authToken="server-token"><authentication-token>server-token</authentication-token></user>`)
	case !isServer:
		deny()
	case r.Method == http.MethodPut && strings.HasPrefix(path, "/devices/"):
		f.published, f.https = r.URL.Query()["Connection[][uri]"], r.URL.Query().Get("httpsEnabled")
	case path == "/servers.xml":
		b, _ := io.ReadAll(r.Body)
		f.serversBody = string(b)
	case path == "/api/v2/resources":
		fmt.Fprint(w, `[{"clientIdentifier":"`+strings.Repeat("a", 40)+`","provides":"server","owned":true}]`)
	case path == "/api/v2/server/access_tokens":
		f.lists++
		if f.serversBody == "" {
			// Real plex.tv takes the token for a server's only once it
			// has sent servers.xml.
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"errors":[{"code":1080,"message":"A valid server token is required to perform this action"}]}`)
			return
		}
		member := `<access_token token="access-member" owned="0"><invited id="2" username="member" home="1" restricted="1"/></access_token>`
		if f.noMember {
			member = ""
		}
		fmt.Fprint(w, `<access_tokens><access_token token="server-token" owned="1"><invited id="1" username="owner" home="1"/></access_token>`+member+`</access_tokens>`)
	case path == "/services/pubsub/servers":
		host := r.Host
		if f.pubsub != "" {
			host = f.pubsub
		}
		fmt.Fprint(w, `<Servers><Server host="`+host+`"/></Servers>`)
	case strings.HasPrefix(path, "/sub/eventsource/1/"):
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		f.mu.Unlock()
		defer f.mu.Lock()
		for {
			select {
			case m := <-f.events:
				fmt.Fprintf(w, "data: %s\n\n", m)
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	case strings.HasSuffix(path, "/certificate/subject"):
		fmt.Fprintf(w, `<subject commonName="*.%s.plex.direct" subject="%s"/>`, f.hash(), base64.StdEncoding.EncodeToString(f.subject()))
	case strings.HasSuffix(path, "/certificate/csr"):
		f.csrs++
		if f.limited {
			http.Error(w, "Too many", http.StatusTooManyRequests)
			return
		}
		_, p, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		part, err := multipart.NewReader(r.Body, p["boundary"]).NextPart()
		if err != nil || part.FormName() != "file" || part.FileName() != "" {
			http.Error(w, "Blank CSR", http.StatusUnprocessableEntity)
			return
		}
		raw, _ := io.ReadAll(part)
		block, _ := pem.Decode(raw)
		req, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil || block.Type != "NEW CERTIFICATE REQUEST" || string(req.RawSubject) != string(f.subject()) || len(req.Extensions) > 0 {
			http.Error(w, "bad CSR", http.StatusUnprocessableEntity)
			return
		}
		name := "*." + f.hash() + ".plex.direct"
		tpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(0, 3, 0), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, _ := x509.CreateCertificate(rand.Reader, tpl, f.ca, req.PublicKey, f.caKey)
		f.cert = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), f.caPEM...)
	case strings.HasSuffix(path, "/certificate/download"):
		switch {
		case f.signing:
			w.WriteHeader(http.StatusAccepted)
		case f.garbage:
			fmt.Fprint(w, "nope")
		default:
			w.Write(f.cert)
		}
	case path == "/devices.xml":
		fmt.Fprint(w, `<MediaContainer><Device id="55" clientIdentifier="`+strings.Repeat("a", 40)+`" provides="server"/></MediaContainer>`)
	case r.Method == http.MethodDelete && path == "/devices/55.xml":
		f.deletes++
		f.linked = false
	default:
		http.NotFound(w, r)
	}
}

func (f *tvFake) do(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func newLinkedServer(t *testing.T, f *tvFake) *Server {
	core := &testCore{routes: map[string]http.HandlerFunc{}}
	core.answer("GET /userviews", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{{ID: "lib1", Name: "Movies", CollectionType: dto.CollectionMovies}}})
	cfg := config.PlexBridgeSettings{Profiles: map[string]string{"1": "p1", "2": "p2"}, PublishURLs: []string{"http://192.168.1.5:32400"}}
	s := New(Deps{CacheDir: t.TempDir(), Core: core, Sessions: testSessions{}, Users: testUsers{}, PlexTV: f.srv.URL}, cfg, strings.Repeat("a", 40))
	t.Cleanup(func() { s.link.stop(); s.ids.close() })
	return s
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func asked(s *Server, token string) int {
	r := httptest.NewRequest(http.MethodGet, "/library/sections", nil)
	r.Host = "192.168.1.5:32400"
	if token != "" {
		r.Header.Set("X-Plex-Token", token)
	}
	_, code := s.identify(r)
	return code
}

func TestLinkPublishesAndGetsACertificate(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	u, err := s.link.startLink()
	if err != nil || !strings.Contains(u, "code=pincode") || !strings.HasPrefix(u, "https://app.plex.tv/auth#?") {
		t.Fatalf("link page %q, %v", u, err)
	}
	f.do(func() { f.approved = true })
	waitFor(t, "linked", s.link.linked)
	waitFor(t, "certificate", func() bool { return s.link.cert.Load() != nil })
	waitFor(t, "published with TLS", func() bool {
		var ok bool
		f.do(func() { ok = f.https == "1" })
		return ok
	})
	f.do(func() {
		if len(f.published) != 1 || f.published[0] != "http://192.168.1.5:32400" {
			t.Errorf("published %v", f.published)
		}
		var doc struct {
			Server struct {
				Port    int    `xml:"port,attr"`
				Machine string `xml:"machineIdentifier,attr"`
			} `xml:"Server"`
			Dirs []tvSection `xml:"Directory"`
		}
		if err := xml.Unmarshal([]byte(f.serversBody), &doc); err != nil || doc.Server.Port != 32400 || doc.Server.Machine == "" || len(doc.Dirs) != 1 || doc.Dirs[0].Title != "Movies" {
			t.Errorf("servers.xml %s: %v", f.serversBody, err)
		}
	})
	name, pass, linked := s.link.owner()
	if name != "owner" || !pass || !linked {
		t.Errorf("owner %q pass %v linked %v", name, pass, linked)
	}
	// The account token is not kept, the server token only in a private file.
	s.link.mu.Lock()
	raw, _ := json.Marshal(s.link.st)
	s.link.mu.Unlock()
	if strings.Contains(string(raw), "acct-owner") {
		t.Error("the owner's account token was kept")
	}
	file := filepath.Join(s.link.dir, "plextv.json")
	saved, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(saved), "server-token") || strings.Contains(string(saved), "acct-owner") || strings.Contains(string(saved), "access-member") {
		t.Errorf("saved link %s: %v", saved, err)
	}
	if fi, err := os.Stat(file); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("saved link mode %v: %v", fi.Mode(), err)
	}
}

func TestTokensOfTheAccount(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	s.link.publish(context.Background(), "server-token")
	if err := s.link.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := asked(s, "server-token"); code != 0 {
		t.Errorf("owner by the server token: %d", code)
	}
	// A shared person's token is learnt from the list, once.
	if code := asked(s, "access-member"); code != 0 {
		t.Errorf("member by the synced token: %d", code)
	}
	c, _ := s.identify(func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Plex-Token", "access-member")
		return r
	}())
	if c.Profile.ID != "p2" {
		t.Errorf("member sees profile %q, want p2", c.Profile.ID)
	}
	// An account token of a member is checked at plex.tv, then kept.
	var before int
	f.do(func() { before = f.userAsk })
	for range 3 {
		if code := asked(s, "acct-member"); code != 0 {
			t.Errorf("member by the account token: %d", code)
		}
	}
	f.do(func() {
		if f.userAsk != before+1 {
			t.Errorf("plex.tv asked %d times for one token", f.userAsk-before)
		}
	})
	// A real account that has no access, and nonsense, are refused.
	if code := asked(s, "acct-stranger"); code != http.StatusUnauthorized {
		t.Errorf("stranger: %d", code)
	}
	if code := asked(s, "nonsense"); code != http.StatusUnauthorized {
		t.Errorf("unknown token: %d", code)
	}
	// The bridge's own tokens keep working, and a stale one is not taken
	// to plex.tv.
	f.do(func() { before = f.userAsk })
	if code := asked(s, "plex-p3"); code != 0 {
		t.Errorf("bridge token: %d", code)
	}
	if code := asked(s, base64.URLEncoding.EncodeToString(make([]byte, 32))); code != http.StatusUnauthorized {
		t.Errorf("stale bridge token: %d", code)
	}
	f.do(func() {
		if f.userAsk != before {
			t.Errorf("plex.tv asked %d times about the bridge's tokens", f.userAsk-before)
		}
	})
	// While plex.tv is away, known tokens work and a new one is 503.
	f.do(func() { f.down = true })
	if code := asked(s, "access-member"); code != 0 {
		t.Errorf("known token without plex.tv: %d", code)
	}
	time.Sleep(20 * time.Millisecond)
	s.link.mu.Lock()
	s.link.lastSync = time.Time{}
	s.link.mu.Unlock()
	if code := asked(s, "acct-new"); code != http.StatusServiceUnavailable {
		t.Errorf("new token without plex.tv: %d", code)
	}
}

func TestPeopleWithoutAProfileAreRefused(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	// The request comes from a network whose callers get a profile without
	// a token: a token that is not let in must not fall back to that.
	s.cfg.Profiles = map[string]string{"1": "p1"}
	s.cfg.LocalProfileID, s.cfg.LocalNetworks = "p3", []string{"192.0.2.0/24"}
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	s.link.publish(context.Background(), "server-token")
	if err := s.link.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.link.stop() // the settings change below; nothing may read them meanwhile
	if code := asked(s, ""); code != 0 {
		t.Errorf("no token from the local network: %d", code)
	}
	for _, token := range []string{"access-member", "acct-member", "acct-stranger"} {
		if code := asked(s, token); code != http.StatusUnauthorized {
			t.Errorf("%s without a profile: %d", token, code)
		}
	}
	// Nor the owner, when the owner has none.
	s.cfg.Profiles = map[string]string{"2": "p2"}
	for _, token := range []string{"server-token", "acct-owner"} {
		if code := asked(s, token); code != http.StatusUnauthorized {
			t.Errorf("owner by %s without a profile: %d", token, code)
		}
	}
}

// linkAndSettle links and waits for the first round of work (sync, publish,
// certificate), so that its requests do not mix into what a test counts.
func linkAndSettle(t *testing.T, s *Server) {
	t.Helper()
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "certificate", func() bool { return s.link.cert.Load() != nil })
}

func TestGuessedTokensCostLittle(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	linkAndSettle(t, s)
	if err := s.link.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := asked(s, "acct-member"); code != 0 {
		t.Fatalf("member: %d", code)
	}
	var lists, users int
	f.do(func() { lists, users = f.lists, f.userAsk })
	s.link.mu.Lock()
	s.link.lastSync = time.Time{}
	s.link.mu.Unlock()
	// Made-up tokens do not fetch the list, and one client gets only a few
	// of them to plex.tv.
	for i := range 3 * asksPerClient {
		want := http.StatusUnauthorized
		if i >= asksPerClient-1 { // not asked about: that is no verdict
			want = http.StatusServiceUnavailable
		}
		if code := asked(s, fmt.Sprintf("guess-%d", i)); code != want {
			t.Fatalf("guess %d: %d, want %d", i, code, want)
		}
	}
	f.do(func() {
		if f.lists != lists {
			t.Errorf("the list was fetched %d times for made-up tokens", f.lists-lists)
		}
		// The member's check came from the same client and counted too.
		if f.userAsk-users != asksPerClient-1 {
			t.Errorf("plex.tv asked %d times, want %d", f.userAsk-users, asksPerClient-1)
		}
	})
	// Known people keep their answer through a sync, while plex.tv is away.
	if err := s.link.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.do(func() { f.down = true })
	if code := asked(s, "acct-member"); code != 0 {
		t.Errorf("member after a sync without plex.tv: %d", code)
	}
}

func TestRemovedPeopleLoseAccess(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	linkAndSettle(t, s)
	for _, token := range []string{"acct-member", "access-member", "acct-owner"} {
		if code := asked(s, token); code != 0 {
			t.Fatalf("%s: %d", token, code)
		}
	}
	// The owner stops sharing with the member; the next sync learns it.
	f.do(func() { f.noMember = true })
	if err := s.link.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code := asked(s, "access-member"); code != http.StatusUnauthorized {
		t.Errorf("removed member by the old access token: %d", code)
	}
	f.do(func() { f.down = true })
	if code := asked(s, "acct-member"); code != http.StatusServiceUnavailable {
		t.Errorf("removed member by the account token while plex.tv is away: %d", code)
	}
	if code := asked(s, "acct-owner"); code != 0 {
		t.Errorf("owner while plex.tv is away: %d", code)
	}
}

func TestTokensStayOutOfErrors(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	// Nothing listens where the calls go.
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := dead.Addr().String()
	dead.Close()
	tv := &plexTV{base: "http://" + addr, client: &http.Client{Timeout: time.Second}, machine: "m", setupID: "x", name: func() string { return "n" }}
	if _, err := tv.accessTokens(context.Background(), "secret-token"); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error %v", err)
	}
	if err := tv.servers(context.Background(), "secret-token", tvServer{}); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error %v", err)
	}
	f.do(func() { f.pubsub = addr })
	if err := s.link.stream(context.Background(), "server-token", 1); err == nil || strings.Contains(err.Error(), "server-token") {
		t.Errorf("event stream error %v", err)
	}
}

func TestCertificateRequestsAreRare(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "certificate", func() bool { return s.link.cert.Load() != nil })
	csrs := func(want int) {
		t.Helper()
		f.do(func() {
			if f.csrs != want {
				t.Errorf("%d certificate requests, want %d", f.csrs, want)
			}
		})
	}
	ago := func(d time.Duration) {
		s.link.mu.Lock()
		s.link.st.CertAsked, s.link.certTry = time.Now().Add(-d), time.Time{}
		s.link.mu.Unlock()
	}
	// plex.tv asks for a new one; the last request was just now.
	s.link.event(context.Background(), `<Message command="refreshCertificate"/>`)
	s.link.renewCert(context.Background(), "server-token")
	csrs(1)
	// A day later it is asked for.
	first := s.link.cert.Load()
	ago(25 * time.Hour)
	s.link.event(context.Background(), `<Message command="refreshCertificate"/>`)
	waitFor(t, "a new certificate", func() bool { return s.link.cert.Load() != first })
	csrs(2)
	// plex.tv says too many: two days without asking.
	f.do(func() { f.limited = true })
	ago(25 * time.Hour)
	s.link.event(context.Background(), `<Message command="refreshCertificate"/>`)
	waitFor(t, "blocked", func() bool {
		s.link.mu.Lock()
		defer s.link.mu.Unlock()
		return time.Until(s.link.st.CertBlocked) > 47*time.Hour
	})
	ago(25 * time.Hour)
	s.link.renewCert(context.Background(), "server-token")
	csrs(3)
	f.do(func() { f.limited = false })
	s.link.mu.Lock()
	s.link.st.CertBlocked = time.Time{}
	s.link.mu.Unlock()
	ago(time.Hour)
	if err := s.link.unlink(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.link.linked() {
		t.Error("unlink kept the link")
	}
	f.do(func() {
		if f.deletes != 1 {
			t.Errorf("device removed %d times", f.deletes)
		}
	})
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	// A new link has a new name, which gets its certificate at once.
	waitFor(t, "a certificate for the new name", func() bool { return s.link.direct() == fmt.Sprintf("%032x", 2) })
	csrs(4)
	// If that one is lost, the name has had its request for the day.
	forget := func() {
		s.link.cert.Store(nil)
		s.link.mu.Lock()
		s.link.certTry = time.Time{}
		s.link.mu.Unlock()
	}
	forget()
	s.link.renewCert(context.Background(), "server-token")
	csrs(4)
	// Neither unlinking nor a new claim resets the count for all names:
	// plex.tv counts by the machine.
	for range 2 {
		if err := s.link.unlink(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "certificate, or the reason why not", func() bool {
			return s.link.cert.Load() != nil || strings.Contains(s.link.status().Error, "linked too often")
		})
	}
	csrs(certsPerDay)
	if s.link.cert.Load() != nil {
		t.Error("the old link's certificate is still served")
	}
}

func TestCertificatesPlexTVDoesNotFinish(t *testing.T) {
	w := certWait
	certWait = 50 * time.Millisecond
	t.Cleanup(func() { certWait = w }) // after the link's work stopped
	f := newTVFake(t)
	f.signing = true
	s := newLinkedServer(t, f)
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	pending := func() bool {
		s.link.mu.Lock()
		defer s.link.mu.Unlock()
		return s.link.st.CertPending
	}
	waitFor(t, "asked", pending)
	// Later ticks look again, but only now and then.
	f.do(func() { f.csrs = 0 })
	for range 5 {
		s.link.renewCert(context.Background(), "server-token")
	}
	f.do(func() {
		if f.csrs != 0 {
			t.Errorf("%d new requests while one is pending", f.csrs)
		}
	})
	if !pending() {
		t.Error("the pending request was dropped")
	}
	// A day without a certificate: the request is given up, the next one
	// is due.
	s.link.mu.Lock()
	s.link.st.CertAsked = time.Now().Add(-25 * time.Hour)
	s.link.mu.Unlock()
	s.link.renewCert(context.Background(), "server-token")
	if pending() {
		t.Error("still waiting after a day")
	}
	// What plex.tv sends does not fit: also given up.
	f.do(func() { f.signing, f.garbage = false, true })
	s.link.mu.Lock()
	s.link.certTry = time.Time{}
	s.link.mu.Unlock()
	s.link.renewCert(context.Background(), "server-token")
	f.do(func() {
		if f.csrs != 1 {
			t.Errorf("%d requests after giving up, want 1", f.csrs)
		}
	})
	if pending() || s.link.cert.Load() != nil {
		t.Errorf("pending %v after a broken certificate", pending())
	}
}

// flaky fails Accept a few times the way a host out of file descriptors does.
type flaky struct {
	net.Listener
	fails int
}

func (l *flaky) Accept() (net.Conn, error) {
	if l.fails > 0 {
		l.fails--
		return nil, errors.New("accept: too many open files")
	}
	return l.Listener.Accept()
}

func TestListenerOutlivesAcceptErrors(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	both := newSniffListener(&flaky{Listener: ln, fails: 3}, func(string) *tls.Certificate { return nil })
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })}
	go srv.Serve(both)
	defer srv.Close()
	res, err := http.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
}

func TestOnePortForHTTPAndTLS(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "certificate", func() bool { return s.link.cert.Load() != nil })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	both := newSniffListener(ln, s.certificate)
	srv := &http.Server{Handler: s.Handler()}
	go srv.Serve(both)
	defer srv.Close()
	addr := ln.Addr().String()
	res, err := http.Get("http://" + addr + "/identity")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("plain: %v", err)
	}
	res.Body.Close()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(f.caPEM)
	name := "127-0-0-1." + fakeHash + ".plex.direct"
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: name},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		},
	}}
	res, err = client.Get("https://" + name + "/identity")
	if err != nil {
		t.Fatalf("tls: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), `claimed="1"`) {
		t.Errorf("identity over TLS: %s", body)
	}
}

func TestEventsTriggerASync(t *testing.T) {
	f := newTVFake(t)
	s := newLinkedServer(t, f)
	if err := s.link.claim(context.Background(), "acct-owner", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "present", s.link.present.Load)
	// The first sync after linking is done; only the event brings another.
	waitFor(t, "first sync", func() bool {
		s.link.mu.Lock()
		defer s.link.mu.Unlock()
		return len(s.link.st.Members) == 2
	})
	s.link.mu.Lock()
	s.link.st.Members = s.link.st.Members[:1]
	s.link.index()
	s.link.mu.Unlock()
	f.events <- `<Message command="notifySharingChange"/>`
	waitFor(t, "synced after the event", func() bool {
		s.link.mu.Lock()
		defer s.link.mu.Unlock()
		return len(s.link.st.Members) == 2
	})
}
