package plexbridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// plexTV is plex.tv as the server sees it: sign-in, claiming, publishing,
// users and certificates. Two identities talk to it: the server itself
// (machineIdentifier, "Plex Media Server") and the setup page that signs the
// owner in. Every host can be replaced by one base URL, for tests.
type plexTV struct {
	base    string // "" means the real hosts
	client  *http.Client
	events  *http.Client // for the event stream, which stays open
	machine string
	setupID string
	name    func() string
}

// tvError is an answer of plex.tv that is not a success.
type tvError struct {
	Status  int
	Code    int
	Message string
}

func (e *tvError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("plex.tv: %d %s (code %d)", e.Status, e.Message, e.Code)
	}
	return fmt.Sprintf("plex.tv: %d", e.Status)
}

// status returns the HTTP status of a plex.tv refusal, 0 for anything else
// (plex.tv not reachable).
func status(err error) int {
	var te *tvError
	if errors.As(err, &te) {
		return te.Status
	}
	return 0
}

func (p *plexTV) url(host, path string) string {
	if p.base != "" {
		return strings.TrimRight(p.base, "/") + path
	}
	return "https://" + host + path
}

type call struct {
	method, host, path string
	query              url.Values
	token              string
	server             bool // as the server, not as its setup page
	body               io.Reader
	contentType        string
	accept             string
}

func (p *plexTV) do(ctx context.Context, c call) (*http.Response, error) {
	target := p.url(c.host, c.path)
	if len(c.query) > 0 {
		target += "?" + c.query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, c.method, target, c.body)
	if err != nil {
		return nil, err
	}
	h := req.Header
	if c.server {
		h.Set("X-Plex-Product", "Plex Media Server")
		h.Set("X-Plex-Version", Version)
		h.Set("X-Plex-Client-Identifier", p.machine)
		h.Set("X-Plex-Device-Name", p.name())
		h.Set("X-Plex-Device", "Linux")
		h.Set("X-Plex-Platform", "Linux")
		h.Set("X-Plex-Platform-Version", runtime.GOARCH)
		h.Set("X-Plex-Provides", "server")
		h.Set("User-Agent", "Plex Media Server/"+Version)
	} else {
		h.Set("X-Plex-Product", "mediastorm")
		h.Set("X-Plex-Version", "1.0")
		h.Set("X-Plex-Client-Identifier", p.setupID)
		h.Set("X-Plex-Device-Name", p.name()+" setup")
		h.Set("X-Plex-Device", "Web")
		h.Set("X-Plex-Platform", "Web")
		h.Set("User-Agent", "mediastorm/1.0")
	}
	if c.token != "" {
		h.Set("X-Plex-Token", c.token)
	}
	if c.contentType != "" {
		h.Set("Content-Type", c.contentType)
	}
	accept := c.accept
	if accept == "" {
		accept = "application/json"
	}
	h.Set("Accept", accept)
	res, err := p.client.Do(req)
	if err != nil {
		return nil, hideQuery(err)
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		return nil, readError(res)
	}
	return res, nil
}

// hideQuery drops the query from the URL a failed request names: some calls
// carry the server's token there, and the error ends up in the log and on
// the admin page.
func hideQuery(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		ue.URL, _, _ = strings.Cut(ue.URL, "?")
	}
	return err
}

// eventClient waits only so long for the event host to answer; the stream
// itself may then stay open for hours.
func eventClient(base string) *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	if base == "" {
		// The regional hosts show the certificate of pubsub.plex.tv.
		tr.TLSClientConfig = &tls.Config{ServerName: "pubsub.plex.tv", MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: tr}
}

func readError(res *http.Response) error {
	e := &tvError{Status: res.StatusCode}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	var j struct {
		Errors []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	var x struct {
		Errors []struct {
			Code    int    `xml:"code,attr"`
			Message string `xml:"message,attr"`
		} `xml:"error"`
	}
	if json.Unmarshal(raw, &j) == nil && len(j.Errors) > 0 {
		e.Code, e.Message = j.Errors[0].Code, j.Errors[0].Message
	} else if xml.Unmarshal(raw, &x) == nil && len(x.Errors) > 0 {
		e.Code, e.Message = x.Errors[0].Code, x.Errors[0].Message
	}
	return e
}

func (p *plexTV) json(ctx context.Context, c call, out any) error {
	res, err := p.do(ctx, c)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}

func (p *plexTV) xml(ctx context.Context, c call, out any) error {
	c.accept = "application/xml"
	res, err := p.do(ctx, c)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return xml.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
}

// ---- sign-in of the owner

type tvPin struct {
	ID        int64  `json:"id"`
	Code      string `json:"code"`
	AuthToken string `json:"authToken"`
	ExpiresIn int    `json:"expiresIn"`
}

func (p *plexTV) createPin(ctx context.Context) (tvPin, error) {
	var pin tvPin
	err := p.json(ctx, call{method: http.MethodPost, host: "plex.tv", path: "/api/v2/pins", query: url.Values{"strong": {"true"}}}, &pin)
	return pin, err
}

func (p *plexTV) checkPin(ctx context.Context, id int64, code string) (tvPin, error) {
	var pin tvPin
	err := p.json(ctx, call{method: http.MethodGet, host: "plex.tv", path: "/api/v2/pins/" + strconv.FormatInt(id, 10), query: url.Values{"code": {code}}}, &pin)
	return pin, err
}

// authURL is the page where the owner approves the setup page's PIN.
func (p *plexTV) authURL(code string) string {
	q := url.Values{"clientID": {p.setupID}, "code": {code}, "context[device][product]": {"mediastorm"}, "context[device][deviceName]": {p.name()}}
	return "https://app.plex.tv/auth#?" + q.Encode()
}

// tvUser is an account as plex.tv describes it.
type tvUser struct {
	ID           int64  `json:"id"`
	UUID         string `json:"uuid"`
	Username     string `json:"username"`
	Title        string `json:"title"`
	Home         bool   `json:"home"`
	Restricted   bool   `json:"restricted"`
	Subscription struct {
		Active bool `json:"active"`
	} `json:"subscription"`
}

func (u tvUser) name() string {
	if u.Username != "" {
		return u.Username
	}
	return u.Title
}

// user names the account behind a token.
func (p *plexTV) user(ctx context.Context, token string, server bool) (tvUser, error) {
	var u tvUser
	err := p.json(ctx, call{method: http.MethodGet, host: "plex.tv", path: "/api/v2/user", query: url.Values{"includeSubscriptions": {"1"}}, token: token, server: server}, &u)
	return u, err
}

// ---- claiming

func (p *plexTV) claimToken(ctx context.Context, account string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	if err := p.json(ctx, call{method: http.MethodGet, host: "plex.tv", path: "/api/claim/token.json", token: account}, &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("plex.tv gave no claim token")
	}
	return out.Token, nil
}

// exchange turns a claim token into the server's own token.
func (p *plexTV) exchange(ctx context.Context, claim string) (string, error) {
	var out struct {
		Token string `xml:"authentication-token"`
		Attr  string `xml:"authToken,attr"`
	}
	err := p.xml(ctx, call{method: http.MethodPost, host: "plex.tv", path: "/api/claim/exchange", query: url.Values{"token": {claim}}, server: true}, &out)
	if err != nil {
		return "", err
	}
	if t := strings.TrimSpace(out.Token); t != "" {
		return t, nil
	}
	if out.Attr != "" {
		return out.Attr, nil
	}
	return "", errors.New("plex.tv gave no server token")
}

type tvDevice struct {
	ID         string `xml:"id,attr"`
	Identifier string `xml:"clientIdentifier,attr"`
	Provides   string `xml:"provides,attr"`
}

func (p *plexTV) devices(ctx context.Context, token string) ([]tvDevice, error) {
	var out struct {
		Devices []tvDevice `xml:"Device"`
	}
	err := p.xml(ctx, call{method: http.MethodGet, host: "plex.tv", path: "/devices.xml", token: token, server: true}, &out)
	return out.Devices, err
}

func (p *plexTV) deleteDevice(ctx context.Context, token, id string) error {
	res, err := p.do(ctx, call{method: http.MethodDelete, host: "plex.tv", path: "/devices/" + url.PathEscape(id) + ".xml", token: token, server: true, accept: "application/xml"})
	if err == nil {
		res.Body.Close()
	}
	return err
}

// ---- publishing

// publish tells plex.tv where apps reach the server. Only plain http
// addresses are sent; plex.tv adds the plex.direct names itself.
func (p *plexTV) publish(ctx context.Context, token string, uris []string, https bool) error {
	q := url.Values{}
	for _, u := range uris {
		q.Add("Connection[][uri]", u)
	}
	q.Set("httpsEnabled", b01(https))
	q.Set("httpsRequired", "0")
	q.Set("dnsRebindingProtection", "0")
	q.Set("natLoopbackSupported", "0")
	res, err := p.do(ctx, call{method: http.MethodPut, host: "plex.tv", path: "/devices/" + url.PathEscape(p.machine), query: q, token: token, server: true, accept: "application/xml"})
	if err == nil {
		res.Body.Close()
	}
	return err
}

// tvServer is what servers.xml says about the server and its libraries; the
// sharing pages on plex.tv list them. The body is a MediaContainer with the
// Server and one Directory per library beside it.
type tvServer struct {
	Name     string
	Port     int
	Local    []string
	Version  string
	Machine  string
	Sections []tvSection
}

func (srv tvServer) body(now time.Time) ([]byte, error) {
	type server struct {
		Name    string `xml:"name,attr"`
		Local   string `xml:"localAddresses,attr,omitempty"`
		Port    int    `xml:"port,attr"`
		Machine string `xml:"machineIdentifier,attr"`
		Version string `xml:"version,attr"`
		Date    int64  `xml:"date,attr"`
		Relay   string `xml:"relay,attr"`
	}
	doc := struct {
		XMLName     xml.Name    `xml:"MediaContainer"`
		Size        int         `xml:"size,attr"`
		Server      server      `xml:"Server"`
		Directories []tvSection `xml:"Directory"`
	}{Size: 1, Server: server{Name: srv.Name, Local: strings.Join(srv.Local, ","), Port: srv.Port, Machine: srv.Machine, Version: srv.Version, Date: now.Unix(), Relay: "0"}, Directories: srv.Sections}
	return xml.Marshal(doc)
}

type tvSection struct {
	Key      string `xml:"key,attr"`
	Type     string `xml:"type,attr"`
	Title    string `xml:"title,attr"`
	UUID     string `xml:"uuid,attr"`
	Language string `xml:"language,attr"`
}

func (p *plexTV) servers(ctx context.Context, token string, srv tvServer) error {
	body, err := srv.body(time.Now())
	if err != nil {
		return err
	}
	res, err := p.do(ctx, call{method: http.MethodPost, host: "servers.plex.tv", path: "/servers.xml", query: url.Values{"auth_token": {token}}, server: true,
		body: bytes.NewReader(body), contentType: "application/xml", accept: "application/xml"})
	if err == nil {
		res.Body.Close()
	}
	return err
}

type tvResource struct {
	Identifier string `json:"clientIdentifier"`
	Provides   string `json:"provides"`
	Owned      bool   `json:"owned"`
	Presence   bool   `json:"presence"`
}

func (p *plexTV) resources(ctx context.Context, token string) ([]tvResource, error) {
	var out []tvResource
	err := p.json(ctx, call{method: http.MethodGet, host: "plex.tv", path: "/api/v2/resources", query: url.Values{"includeHttps": {"1"}, "includeRelay": {"1"}}, token: token, server: true}, &out)
	return out, err
}

// ---- users

type tvAccess struct {
	Token        string `xml:"token,attr"`
	Owned        string `xml:"owned,attr"`
	AllLibraries string `xml:"allLibraries,attr"`
	Invited      struct {
		ID         int64  `xml:"id,attr"`
		UUID       string `xml:"uuid,attr"`
		Username   string `xml:"username,attr"`
		Title      string `xml:"title,attr"`
		Home       string `xml:"home,attr"`
		Restricted string `xml:"restricted,attr"`
	} `xml:"invited"`
	Sections []struct {
		Key string `xml:"key,attr"`
	} `xml:"section"`
}

// accessTokens lists every person allowed on the server, each with the token
// their apps will send. Only the server's own token may ask.
func (p *plexTV) accessTokens(ctx context.Context, token string) ([]tvAccess, error) {
	var out struct {
		Tokens []tvAccess `xml:"access_token"`
	}
	err := p.xml(ctx, call{method: http.MethodGet, host: "servers.plex.tv", path: "/api/v2/server/access_tokens", query: url.Values{"auth_token": {token}}, server: true}, &out)
	return out.Tokens, err
}

// ---- events

func (p *plexTV) pubsubHosts(ctx context.Context, token string) ([]string, error) {
	var out struct {
		Servers []struct {
			Host string `xml:"host,attr"`
		} `xml:"Server"`
	}
	if err := p.xml(ctx, call{method: http.MethodGet, host: "plex.tv", path: "/services/pubsub/servers", token: token, server: true}, &out); err != nil {
		return nil, err
	}
	var hosts []string
	for _, s := range out.Servers {
		if s.Host != "" {
			hosts = append(hosts, s.Host)
		}
	}
	return hosts, nil
}

// eventURL is the event stream at one of the pubsub hosts. The real ones are
// TLS only; a test stand-in is reached the way its base URL says.
func (p *plexTV) eventURL(host string, owner int64, token string) string {
	scheme := "https"
	if p.base != "" {
		if u, err := url.Parse(p.base); err == nil && u.Scheme != "" {
			scheme = u.Scheme
		}
	}
	return scheme + "://" + host + "/sub/eventsource/" + strconv.FormatInt(owner, 10) + "/" + url.PathEscape(p.machine) + "?" + url.Values{"X-Plex-Token": {token}}.Encode()
}

func b01(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
