package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// obtain returns the raw reflector JSON for the two legs, live through the proxy
// or from files.
func obtain(proxy, reflector, path, searchFile, grabFile string) (search, grab []byte, err error) {
	switch {
	case searchFile != "" && grabFile != "":
		if search, err = os.ReadFile(searchFile); err != nil {
			return nil, nil, err
		}
		grab, err = os.ReadFile(grabFile)
		return search, grab, err
	case proxy != "" && reflector != "":
		if search, err = captureLeg(proxy, reflector, path, "search"); err != nil {
			return nil, nil, err
		}
		grab, err = captureLeg(proxy, reflector, path, "grab")
		return search, grab, err
	default:
		return nil, nil, errors.New("verify needs either -proxy and -reflector, or -search and -grab files")
	}
}

// captureLeg drives one leg through the proxy to the reflector and returns the
// reflector's JSON body. The proxy picks the Prowlarr profile for a search and
// the Radarr profile for a grab (t=get); the reflector's path is the same JSON
// endpoint either way — only the proxy's outgoing profile differs.
func captureLeg(proxy, reflector, path, leg string) ([]byte, error) {
	query := "?t=search&q=ubuntu&cat=5000"
	if leg == "grab" {
		query = "?t=get&id=stealthfp"
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(proxy, "/")+path+query, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-FP-Upstream", strings.TrimRight(reflector, "/"))
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("proxy/reflector returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// extract pulls the fingerprint fields out of a reflector response at the
// configured JSON paths. A missing Akamai field is tolerated (some reflectors
// omit it, and the grab leg's golden may not pin it); a missing JA4 is an error.
func extract(raw []byte, p *pathFlags) (Capture, error) {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Capture{}, fmt.Errorf("not JSON: %w", err)
	}
	c := Capture{
		JA4:       lookup(doc, p.ja4),
		JA4H:      lookup(doc, p.ja4h),
		AkamaiH2:  lookup(doc, p.akamai),
		UserAgent: lookup(doc, p.ua),
		Resumed:   offersPSK(doc),
	}
	if c.JA4 == "" {
		return Capture{}, fmt.Errorf("no JA4 at path %q", p.ja4)
	}
	if c.JA4H == "" {
		c.JA4H = computeJA4H(doc)
	}
	return c, nil
}

// offersPSK reports whether the reflected ClientHello carried pre_shared_key,
// i.e. resumed a TLS session. It understands only tls.peet.ws's layout
// (tls.extensions[].name); with another reflector no capture counts as resumed,
// so update-golden needs full-handshake captures there.
func offersPSK(doc any) bool {
	root, _ := doc.(map[string]any)
	tls, _ := root["tls"].(map[string]any)
	exts, _ := tls["extensions"].([]any)
	for _, e := range exts {
		if m, ok := e.(map[string]any); ok {
			if name, _ := m["name"].(string); strings.HasPrefix(name, "pre_shared_key") {
				return true
			}
		}
	}
	return false
}

// computeJA4H derives JA4H (FoxIO JA4+ spec) from the request a reflector
// echoes: the HTTP/2 HEADERS frame (peet.ws http2.sent_frames) or the HTTP/1
// header list (http1.headers), each entry "name: value" in wire order. Pseudo
// headers, Cookie and Referer are not counted or hashed; the cookie segments
// hash the sorted cookie names and name=value pairs. Returns "" when the
// response echoes no headers.
func computeJA4H(doc any) string {
	root, _ := doc.(map[string]any)
	var lines []any
	version := "11"
	if h2, ok := root["http2"].(map[string]any); ok {
		frames, _ := h2["sent_frames"].([]any)
		for _, f := range frames {
			if m, ok := f.(map[string]any); ok && m["frame_type"] == "HEADERS" {
				lines, _ = m["headers"].([]any)
				version = "20"
				break
			}
		}
	}
	if lines == nil {
		if h1, ok := root["http1"].(map[string]any); ok {
			lines, _ = h1["headers"].([]any)
		}
		if v, _ := root["http_version"].(string); v == "HTTP/1.0" {
			version = "10"
		}
	}
	if lines == nil {
		return ""
	}
	method, _ := root["method"].(string)
	var names, cookies []string
	cookie, referer, lang := "n", "n", "0000"
	for _, l := range lines {
		line, _ := l.(string)
		name, value, ok := strings.Cut(line, ":")
		if !ok || (name == "" && !strings.HasPrefix(line, ":")) {
			continue // not a "name: value" entry
		}
		if strings.HasPrefix(line, ":") { // HTTP/2 pseudo header ":method: GET"
			n, v, _ := strings.Cut(line[1:], ":")
			if n == "method" && method == "" {
				method = strings.TrimSpace(v)
			}
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(name) {
		case "cookie":
			cookie = "c"
			for _, part := range strings.Split(value, ";") {
				if part = strings.TrimSpace(part); part != "" {
					cookies = append(cookies, part)
				}
			}
			continue
		case "referer":
			referer = "r"
			continue
		case "accept-language":
			lang = ja4hLanguage(value)
		}
		names = append(names, name)
	}
	m := strings.ToLower(method)
	if len(m) < 2 {
		m = (m + "00")[:2]
	}
	a := fmt.Sprintf("%s%s%s%s%02d%s", m[:2], version, cookie, referer, min(len(names), 99), lang)
	cookieNames := make([]string, 0, len(cookies))
	for _, c := range cookies {
		n, _, _ := strings.Cut(c, "=")
		cookieNames = append(cookieNames, n)
	}
	sort.Strings(cookieNames)
	sort.Strings(cookies)
	return a + "_" + hash12(names) + "_" + hash12(cookieNames) + "_" + hash12(cookies)
}

// ja4hLanguage is JA4H's language field: the first language of
// Accept-Language, lowercased, without "-" and spaces, cut or zero-padded to
// four. Other non-alphanumerics are hex-encoded here; FoxIO's implementations
// may treat them differently. Golden does not depend on it: neither the proxy
// nor the real stack sends Accept-Language.
func ja4hLanguage(value string) string {
	if i := strings.IndexAny(value, ",;"); i >= 0 {
		value = value[:i]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		switch {
		case r == '-' || r == ' ':
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "%x", r)
		}
	}
	return (b.String() + "0000")[:4]
}

// hash12 is JA4's truncated SHA-256 of a comma-joined list, zeros when empty.
func hash12(items []string) string {
	if len(items) == 0 {
		return "000000000000"
	}
	sum := sha256.Sum256([]byte(strings.Join(items, ",")))
	return hex.EncodeToString(sum[:])[:12]
}

// userAgentOS returns the "(os version)" part of an *arr User-Agent such as
// "Radarr/7.0.3.10918 (alpine 3.24.4)", without the parentheses.
func userAgentOS(ua string) string {
	open, end := strings.LastIndex(ua, "("), strings.LastIndex(ua, ")")
	if open < 0 || end < open {
		return ""
	}
	return strings.TrimSpace(ua[open+1 : end])
}

// releaseLine trims an OS version to name and major.minor ("alpine 3.24.4" ->
// "alpine 3.24"): base images move patch releases often, a different line or OS
// ships a different OpenSSL.
func releaseLine(osVersion string) string {
	name, version, _ := strings.Cut(strings.ToLower(osVersion), " ")
	parts := strings.Split(version, ".")
	if len(parts) > 2 {
		parts = parts[:2]
	}
	return strings.TrimSpace(name + " " + strings.Join(parts, "."))
}

// verifyUA checks the User-Agent the reflector saw: the leg's product
// (Prowlarr for searches, Radarr for grabs) and an OS on the reference stack's
// release line. A capture without a User-Agent (reflector doesn't report it) is
// not judged.
func verifyUA(g Golden, product string, got Capture) []string {
	if got.UserAgent == "" {
		return nil
	}
	var miss []string
	if !strings.HasPrefix(got.UserAgent, product) {
		miss = append(miss, fmt.Sprintf("User-Agent %q is not a %s one", got.UserAgent, strings.TrimSuffix(product, "/")))
	}
	if g.UserAgentOS != "" && releaseLine(userAgentOS(got.UserAgent)) != releaseLine(g.UserAgentOS) {
		miss = append(miss, fmt.Sprintf("User-Agent OS %q is not the reference stack's %q (that OS ships the OpenSSL behind the JA4)", userAgentOS(got.UserAgent), g.UserAgentOS))
	}
	return miss
}

// uncheckedUA names the User-Agent checks verifyUA had to skip, so a match is
// not reported without saying what it did not cover.
func uncheckedUA(g Golden, got Capture) []string {
	if got.UserAgent == "" {
		return []string{"User-Agent (the reflector reported none; check -ua-path)"}
	}
	if g.UserAgentOS == "" {
		return []string{"User-Agent OS (golden has no userAgentOS)"}
	}
	return nil
}

// lookup walks a dotted path through decoded JSON objects and returns the value
// as a string, or "" if any segment is missing or not an object.
func lookup(doc any, path string) string {
	cur := doc
	for _, seg := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur, ok = m[seg]
		if !ok {
			return ""
		}
	}
	switch v := cur.(type) {
	case string:
		return v
	case float64:
		return fmt.Sprintf("%v", v)
	default:
		return ""
	}
}

// verifyLeg returns the mismatches between golden and a capture: JA4 is an exact
// match, JA4H a prefix match (cookie-hash segments are unstable), Akamai exact
// when golden pins it.
func verifyLeg(g Leg, got Capture) []string {
	var miss []string
	if g.JA4 != got.JA4 && (g.JA4Resumed == "" || g.JA4Resumed != got.JA4) {
		want := g.JA4
		if g.JA4Resumed != "" {
			want += " (resumed: " + g.JA4Resumed + ")"
		}
		miss = append(miss, fmt.Sprintf("JA4 %s != %s", got.JA4, want))
	}
	if g.JA4HPrefix != "" && !strings.HasPrefix(got.JA4H, g.JA4HPrefix) {
		miss = append(miss, fmt.Sprintf("JA4H %s does not start with %s", got.JA4H, g.JA4HPrefix))
	}
	if g.AkamaiH2 != "" && g.AkamaiH2 != got.AkamaiH2 {
		miss = append(miss, fmt.Sprintf("Akamai H2 %s != %s", got.AkamaiH2, g.AkamaiH2))
	}
	return miss
}

func reportLeg(name string, g Leg, got Capture, miss []string) {
	status := "ok"
	if len(miss) > 0 {
		status = "DRIFT"
	}
	fmt.Printf("\n%s: %s\n", name, status)
	want := g.JA4
	if got.Resumed && g.JA4Resumed != "" && got.JA4 != g.JA4 {
		want = g.JA4Resumed + " (resumed session)"
	}
	fmt.Printf("  JA4   got %s  want %s\n", dash(got.JA4), dash(want))
	fmt.Printf("  JA4H  got %s  want %s…\n", dash(got.JA4H), dash(g.JA4HPrefix))
	if got.UserAgent != "" {
		fmt.Printf("  UA    got %s\n", got.UserAgent)
	}
	if g.AkamaiH2 != "" || got.AkamaiH2 != "" {
		fmt.Printf("  H2    got %s  want %s\n", dash(got.AkamaiH2), dash(g.AkamaiH2))
	}
	for _, m := range miss {
		fmt.Printf("  - %s\n", m)
	}
}

// ja4hPrefix keeps the first two JA4H segments (shape + header hash) and drops
// the cookie-name/value hashes, which are unstable for a cookieless client.
func ja4hPrefix(ja4h string) string {
	parts := strings.Split(ja4h, "_")
	if len(parts) >= 2 {
		return parts[0] + "_" + parts[1]
	}
	return ja4h
}

func prefix(leg string, miss []string) []string {
	out := make([]string, len(miss))
	for i, m := range miss {
		out[i] = leg + ": " + m
	}
	return out
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func loadGolden(path string) (Golden, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Golden{}, err
	}
	var g Golden
	if err := json.Unmarshal(b, &g); err != nil {
		return Golden{}, fmt.Errorf("%s: %w", path, err)
	}
	if g.Search.JA4 == "" || g.Grab.JA4 == "" || g.Search.JA4HPrefix == "" || g.Grab.JA4HPrefix == "" {
		return Golden{}, fmt.Errorf("%s: golden is missing a search or grab JA4 or JA4H prefix", path)
	}
	shareResumedJA4(&g)
	return g, nil
}

// defaultGolden locates golden.json next to this tool, so the command works from
// any working directory, falling back to the bare name.
func defaultGolden() string {
	if _, self, _, ok := runtime.Caller(0); ok {
		p := filepath.Join(filepath.Dir(self), "golden.json")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "golden.json"
}
