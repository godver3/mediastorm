package plexbridge

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The plex.direct certificate. plex.tv signs a wildcard name that public DNS
// resolves to the address inside it (192-168-1-5.<hash>.plex.direct), so
// apps reach the server over TLS on the LAN. plex.tv allows only a few
// requests per server: the bridge asks at most once a day for the same name and
// keeps what it got. Each new link comes with a new name, which cannot wait for
// a day: no app would reach the server over TLS until then.

// certsPerDay is how many certificates a server that is linked again and again
// may ask for in a day.
const certsPerDay = 5

const (
	certFile    = "plexdirect.pem"
	keyFile     = "plexdirect.key"
	pendingFile = "plexdirect.pending.key"
)

func removeCert(dir string) {
	if dir == "" {
		return
	}
	for _, f := range []string{certFile, keyFile, pendingFile} {
		_ = os.Remove(filepath.Join(dir, f))
	}
}

func (l *link) loadCert() {
	if l.dir == "" {
		return
	}
	c, err := tls.LoadX509KeyPair(filepath.Join(l.dir, certFile), filepath.Join(l.dir, keyFile))
	if err != nil {
		return
	}
	if c.Leaf == nil && len(c.Certificate) > 0 {
		c.Leaf, _ = x509.ParseCertificate(c.Certificate[0])
	}
	l.cert.Store(&c)
}

// certExpiry is when the certificate ends (zero without one).
func (l *link) certExpiry() time.Time {
	if c := l.cert.Load(); c != nil && c.Leaf != nil {
		return c.Leaf.NotAfter
	}
	return time.Time{}
}

// certReason says why a certificate is needed now, or "".
func (l *link) certReason(now time.Time) string {
	l.mu.Lock()
	want := l.certWant
	l.mu.Unlock()
	c := l.cert.Load()
	if c == nil || c.Leaf == nil {
		return "missing"
	}
	if want != "" {
		return want
	}
	life := c.Leaf.NotAfter.Sub(c.Leaf.NotBefore)
	left := c.Leaf.NotAfter.Sub(now)
	if left < life/3 || left < 7*24*time.Hour {
		return "expiring"
	}
	return ""
}

// certWait is how long a new request waits for plex.tv to sign; later
// ticks look again now and then.
var certWait = 90 * time.Second

// tryCert says whether plex.tv may be asked about the certificate now: at
// most every ten minutes, whatever went wrong before.
func (l *link) tryCert(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.certTry) < 10*time.Minute {
		return false
	}
	l.certTry = now
	return true
}

// dropPending gives up on a request: the next due one starts over.
func (l *link) dropPending() {
	l.mu.Lock()
	l.st.CertPending = false
	l.saveLocked()
	l.mu.Unlock()
	_ = os.Remove(filepath.Join(l.dir, pendingFile))
}

// renewCert asks for a certificate when one is due and plex.tv allows it,
// and fetches one that plex.tv was still signing.
func (l *link) renewCert(ctx context.Context, token string) {
	if l.dir == "" {
		return // nowhere to keep a key
	}
	now := time.Now()
	l.mu.Lock()
	pending, asked, blocked, had := l.st.CertPending, l.st.CertAsked, l.st.CertBlocked, l.st.CertFor
	asks := slices.DeleteFunc(slices.Clone(l.st.CertAsks), func(t time.Time) bool { return now.Sub(t) >= 24*time.Hour })
	l.mu.Unlock()
	if pending {
		if now.Sub(asked) > 24*time.Hour {
			l.dropPending()
			l.fail("plex.tv did not sign the certificate in a day: asking again")
		} else if l.tryCert(now) {
			l.fetchCert(ctx, token, false)
		}
		return
	}
	reason := l.certReason(now)
	soon := now.Sub(asked) < 24*time.Hour
	if reason == "" || soon && reason != "missing" || now.Before(blocked) || !l.tryCert(now) {
		return
	}
	cn, subject, err := l.tv.certSubject(ctx, token)
	if err != nil {
		l.fail("no certificate name from plex.tv: %v", err)
		return
	}
	if soon && cn == had {
		return
	}
	if len(asks) >= certsPerDay {
		l.fail("the server was linked too often today: no certificate, and so no secure connection, before %s", asks[0].Add(24*time.Hour).Format("2006-01-02 15:04"))
		return
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		l.fail("certificate key: %v", err)
		return
	}
	// Exactly the subject plex.tv gave: no other names, no extensions.
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{RawSubject: subject, SignatureAlgorithm: x509.SHA256WithRSA}, key)
	if err != nil {
		l.fail("certificate request: %v", err)
		return
	}
	csr := pem.EncodeToMemory(&pem.Block{Type: "NEW CERTIFICATE REQUEST", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := writeSecret(filepath.Join(l.dir, pendingFile), keyPEM); err != nil {
		l.fail("certificate key not saved: %v", err)
		return
	}
	// Counted before sending: a refused request counts at plex.tv as well.
	l.mu.Lock()
	l.st.CertAsked, l.st.CertFor, l.st.CertAsks, l.certWant = now, cn, append(asks, now), ""
	l.saveLocked()
	l.mu.Unlock()
	var invalidIn time.Duration
	if exp := l.certExpiry(); !exp.IsZero() {
		invalidIn = max(time.Until(exp), 0)
	}
	if err := l.tv.sendCSR(ctx, token, csr, reason, invalidIn); err != nil {
		l.mu.Lock()
		if status(err) == http.StatusTooManyRequests {
			l.st.CertBlocked = now.Add(48 * time.Hour)
		}
		l.saveLocked()
		l.mu.Unlock()
		l.fail("plex.tv did not take the certificate request for %s: %v", cn, err)
		return
	}
	l.mu.Lock()
	l.st.CertPending = true
	l.saveLocked()
	l.mu.Unlock()
	log.Printf("[plex-bridge] asked plex.tv for a certificate for %s (%s)", cn, reason)
	l.fetchCert(ctx, token, true)
}

// fetchCert gets the signed certificate: right after the request it waits a
// while for plex.tv to sign, else it looks once.
func (l *link) fetchCert(ctx context.Context, token string, wait bool) {
	deadline := time.Now().Add(certWait)
	for {
		pemData, err := l.tv.downloadCert(ctx, token)
		if err != nil {
			if s := status(err); s == http.StatusNotFound || s == http.StatusUnprocessableEntity {
				l.dropPending() // nothing to fetch
			}
			l.fail("certificate not fetched from plex.tv: %v", err)
			return
		}
		if len(pemData) > 0 {
			if err := l.installCert(token, pemData); err != nil {
				// The key and what plex.tv sent do not fit: start over.
				l.dropPending()
				l.fail("%v", err)
			}
			return
		}
		if !wait || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (l *link) installCert(token string, chain []byte) error {
	keyPEM, err := os.ReadFile(filepath.Join(l.dir, pendingFile))
	if err != nil {
		return fmt.Errorf("certificate key lost: %v", err)
	}
	c, err := tls.X509KeyPair(chain, keyPEM)
	if err != nil {
		return fmt.Errorf("certificate from plex.tv does not fit its key: %v", err)
	}
	c.Leaf, _ = x509.ParseCertificate(c.Certificate[0])
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.st.ServerToken != token {
		return nil // for a link that is gone
	}
	if err = writeSecret(filepath.Join(l.dir, certFile), chain); err == nil {
		err = writeSecret(filepath.Join(l.dir, keyFile), keyPEM)
	}
	if err != nil {
		// Served now; after a restart the next due request gets a new one.
		log.Printf("[plex-bridge] certificate not saved: %v", err)
		removeCert(l.dir)
	}
	_ = os.Remove(filepath.Join(l.dir, pendingFile))
	l.cert.Store(&c)
	l.st.CertPending = false
	l.published = nil // publish again, now with TLS
	l.saveLocked()
	name := ""
	if c.Leaf != nil {
		name = c.Leaf.Subject.CommonName
	}
	log.Printf("[plex-bridge] certificate for %s installed", name)
	l.wake()
	return nil
}

// setAside keeps a file that cannot be read, before a new one takes its place.
func setAside(path string, why error) {
	log.Printf("[plex-bridge] %s cannot be read and is kept as %s.broken: %v", path, filepath.Base(path), why)
	if err := os.Rename(path, path+".broken"); err != nil {
		log.Printf("[plex-bridge] %v", err)
	}
}

func writeSecret(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync() // or a power cut may leave the new name with nothing in it
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// decodeSubject reads the encoded subject plex.tv sends.
func decodeSubject(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, dec := range []func(string) ([]byte, error){base64.StdEncoding.DecodeString, base64.RawStdEncoding.DecodeString, base64.URLEncoding.DecodeString, hex.DecodeString} {
		if b, err := dec(s); err == nil && len(b) > 2 && b[0] == 0x30 {
			return b, nil
		}
	}
	return nil, errors.New("unknown encoding")
}

// ---- one port for HTTP and TLS

// sniffListener hands out plain connections and, when the first byte starts
// a TLS handshake, TLS connections with the certificate for the name the app
// asks for. The first byte is read apart from Accept, so a slow client holds up nobody.
type sniffListener struct {
	net.Listener
	cert  func(name string) *tls.Certificate
	conns chan net.Conn
	errs  chan error
	done  chan struct{}
	once  sync.Once
}

func newSniffListener(ln net.Listener, cert func(name string) *tls.Certificate) *sniffListener {
	l := &sniffListener{Listener: ln, cert: cert, conns: make(chan net.Conn), errs: make(chan error, 1), done: make(chan struct{})}
	go l.loop()
	return l
}

func (l *sniffListener) loop() {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if c := l.cert(hello.ServerName); c != nil {
				return c, nil
			}
			return nil, errors.New("no certificate")
		}}
	var delay time.Duration
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				select {
				case l.errs <- err:
				default:
				}
				return
			}
			// Out of file descriptors and the like pass: wait, as net/http
			// does.
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			select {
			case <-l.done:
				return
			case <-time.After(delay):
			}
			continue
		}
		delay = 0
		go l.sniff(c, cfg)
	}
}

func (l *sniffListener) sniff(c net.Conn, cfg *tls.Config) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	first, err := br.Peek(1)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}
	var out net.Conn = &peekedConn{Conn: c, r: br}
	if first[0] == 0x16 { // TLS handshake record
		if l.cert("") == nil {
			c.Close()
			return
		}
		out = tls.Server(out, cfg)
	}
	select {
	case l.conns <- out:
	case <-l.done:
		c.Close()
	}
}

func (l *sniffListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errs:
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *sniffListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }
