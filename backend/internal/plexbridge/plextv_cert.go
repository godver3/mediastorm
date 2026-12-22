package plexbridge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"time"
)

// ---- certificates

func (p *plexTV) certPath(rest string) string {
	return "/api/v2/devices/" + url.PathEscape(p.machine) + "/certificate/" + rest
}

// certSubject is the name plex.tv will sign: its common name and the exact
// encoded subject the request has to carry.
func (p *plexTV) certSubject(ctx context.Context, token string) (string, []byte, error) {
	var out struct {
		CommonName string `xml:"commonName,attr"`
		Subject    string `xml:"subject,attr"`
	}
	if err := p.xml(ctx, call{method: http.MethodGet, host: "servers.plex.tv", path: p.certPath("subject"), token: token, server: true}, &out); err != nil {
		return "", nil, err
	}
	raw, err := decodeSubject(out.Subject)
	if err != nil || out.CommonName == "" {
		return "", nil, fmt.Errorf("plex.tv certificate subject not understood: %v", err)
	}
	return out.CommonName, raw, nil
}

// sendCSR hands in the request: a multipart part "file" without a file name,
// as plex.tv accepts nothing else.
func (p *plexTV) sendCSR(ctx context.Context, token string, csrPEM []byte, reason string, invalidIn time.Duration) error {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"`)
	h.Set("Content-Type", "application/x-pem-file")
	part, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	part.Write(csrPEM)
	mw.Close()
	q := url.Values{"reason": {reason}, "invalidIn": {strconv.Itoa(int(invalidIn.Seconds()))}}
	res, err := p.do(ctx, call{method: http.MethodPut, host: "servers.plex.tv", path: p.certPath("csr"), query: q, token: token, server: true,
		body: &body, contentType: mw.FormDataContentType(), accept: "application/xml"})
	if err == nil {
		res.Body.Close()
	}
	return err
}

// downloadCert returns the signed certificate with its chain, or nothing
// while plex.tv is still signing.
func (p *plexTV) downloadCert(ctx context.Context, token string) ([]byte, error) {
	res, err := p.do(ctx, call{method: http.MethodGet, host: "servers.plex.tv", path: p.certPath("download"), token: token, server: true, accept: "application/x-pem-file"})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusAccepted {
		return nil, nil
	}
	return io.ReadAll(io.LimitReader(res.Body, 1<<20))
}
