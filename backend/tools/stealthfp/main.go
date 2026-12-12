// Command stealthfp verifies that mediastorm's usenet stealth proxy still
// presents the TLS/HTTP fingerprint of a real Prowlarr (search/caps) and Radarr
// (NZB grab) stack. It drives the two legs mediastorm routes — a Newznab search
// and an NZB grab — through the running proxy to a fingerprint reflector, reads
// back the observed JA4 (TLS), JA4H (HTTP header) and Akamai HTTP/2 fingerprint,
// and compares them against a recorded reference (golden.json) captured from a
// real Prowlarr/Radarr instance.
//
// It is the verification tool of the chore-stealth-proxy-refresh skill. See
// that skill, README.md for usage and ../stealthproxy/README.md for the
// fingerprint background.
//
//	go run ./tools/stealthfp verify -proxy http://127.0.0.1:8191 -reflector https://tls.peet.ws
//	go run ./tools/stealthfp verify -search search.json -grab grab.json      # offline, from files
//	go run ./tools/stealthfp capture -proxy http://127.0.0.1:8191 -reflector https://tls.peet.ws -out .
//	go run ./tools/stealthfp from-arr-log -log radarr.debug.txt -out .       # captures of a REAL instance
//	go run ./tools/stealthfp update-golden -search real-1.json,real-2.json -label "Radarr y (LSIO alpine a.b) on .NET 10 + OpenSSL 3.5.z"
//
// A reflector is any service that answers an HTTP/2 request with JSON describing
// the client's JA4/JA4H/Akamai fingerprint (e.g. tls.peet.ws/api/all). Its field
// names vary, so the JSON paths are flags (-ja4-path, -ja4h-path, -akamai-path,
// -ua-path) with defaults for the peet.ws shape; confirm them for the reflector
// you use. peet.ws reports no JA4H: when the path is empty, stealthfp computes
// JA4H from the request headers the reflector echoes (HTTP/2 HEADERS frame or
// HTTP/1 header list).
// The reflector is reached only through the proxy (X-FP-Upstream), so what it
// fingerprints is the proxy's handshake, never mediastorm's.
//
// Exit status: 0 when every captured fingerprint matches golden, 1 on drift, 2
// on a usage or I/O error. It changes no repository file except golden.json, and
// only on update-golden.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// Golden is the reference fingerprint, captured from a real Prowlarr/Radarr
// stack and committed as golden.json. Update it only with update-golden, from a
// capture of a real instance (never from the proxy itself — that would make the
// check compare the proxy against itself).
type Golden struct {
	CapturedFrom string `json:"capturedFrom"`
	CapturedAt   string `json:"capturedAt"`
	// UserAgentOS is the OS part of the reference instance's User-Agent, e.g.
	// "alpine 3.24.4": the proxy's User-Agent must name the same OS family and
	// release line, since that OS is what ships the OpenSSL behind the JA4.
	UserAgentOS string `json:"userAgentOS,omitempty"`
	Search      Leg    `json:"search"` // Prowlarr profile
	Grab        Leg    `json:"grab"`   // Radarr profile
}

// Leg is the stable part of one profile's fingerprint. JA4H's last two segments
// hash cookie names and values; the proxy sends none, so only the first two
// segments (method/header shape and the header hash) are stable — JA4HPrefix
// holds them and the check is a prefix match.
//
// JA4Resumed is the JA4 of a resumed TLS session: the real stack resumes on
// later connections (pre_shared_key), which adds an extension and changes JA4.
type Leg struct {
	JA4        string `json:"ja4"`
	JA4Resumed string `json:"ja4Resumed,omitempty"`
	JA4HPrefix string `json:"ja4hPrefix"`
	AkamaiH2   string `json:"akamaiH2,omitempty"`
}

// Capture is what a reflector reported for one request.
type Capture struct {
	JA4       string `json:"ja4"`
	JA4H      string `json:"ja4h"`
	AkamaiH2  string `json:"akamaiH2"`
	UserAgent string `json:"userAgent,omitempty"`
	Resumed   bool   `json:"resumed,omitempty"` // the ClientHello offered pre_shared_key
}

var httpClient = &http.Client{Timeout: 30 * time.Second}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "capture":
		err = cmdCapture(os.Args[2:])
	case "update-golden":
		err = cmdUpdateGolden(os.Args[2:])
	case "from-arr-log":
		err = cmdFromArrLog(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "stealthfp: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		if errors.Is(err, errDrift) {
			os.Exit(1) // message already printed
		}
		fmt.Fprintln(os.Stderr, "stealthfp:", err)
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `stealthfp — verify the usenet stealth proxy's fingerprint against a real stack

  verify         compare the proxy's fingerprint (live or from files) against golden.json
  capture        drive both legs through the proxy to a reflector and write search.json/grab.json
  from-arr-log   extract reflector captures of a REAL Prowlarr/Radarr from its debug log
  update-golden  rewrite golden.json legs from captures of a REAL Prowlarr/Radarr instance

Run "stealthfp <command> -h" for flags.
`)
}

// pathFlags are the reflector JSON field locations, shared by the commands that
// read a reflector response.
type pathFlags struct {
	ja4, ja4h, akamai, ua string
}

func addPathFlags(fs *flag.FlagSet) *pathFlags {
	p := &pathFlags{}
	fs.StringVar(&p.ja4, "ja4-path", "tls.ja4", "dotted JSON path to the JA4 string in the reflector response")
	fs.StringVar(&p.ja4h, "ja4h-path", "ja4h", "dotted JSON path to the JA4H string (computed from the echoed headers when absent)")
	fs.StringVar(&p.akamai, "akamai-path", "http2.akamai_fingerprint", "dotted JSON path to the Akamai HTTP/2 fingerprint")
	fs.StringVar(&p.ua, "ua-path", "user_agent", "dotted JSON path to the User-Agent the reflector saw")
	return p
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	proxy := fs.String("proxy", "", "running stealth proxy base URL, e.g. http://127.0.0.1:8191 (live capture)")
	reflector := fs.String("reflector", "", "fingerprint reflector origin reached through the proxy, e.g. https://tls.peet.ws")
	path := fs.String("path", "/api/all", "reflector path that returns the fingerprint JSON")
	searchFile := fs.String("search", "", "search-leg reflector JSON file (offline, instead of -proxy/-reflector)")
	grabFile := fs.String("grab", "", "grab-leg reflector JSON file (offline)")
	goldenPath := fs.String("golden", defaultGolden(), "reference fingerprint file")
	asJSON := fs.Bool("json", false, "print the comparison as JSON")
	p := addPathFlags(fs)
	_ = fs.Parse(args)

	golden, err := loadGolden(*goldenPath)
	if err != nil {
		return err
	}

	searchRaw, grabRaw, err := obtain(*proxy, *reflector, *path, *searchFile, *grabFile)
	if err != nil {
		return err
	}
	search, err := extract(searchRaw, p)
	if err != nil {
		return fmt.Errorf("search capture: %w", err)
	}
	grab, err := extract(grabRaw, p)
	if err != nil {
		return fmt.Errorf("grab capture: %w", err)
	}

	searchMiss := append(verifyLeg(golden.Search, search), verifyUA(golden, "Prowlarr/", search)...)
	grabMiss := append(verifyLeg(golden.Grab, grab), verifyUA(golden, "Radarr/", grab)...)
	notChecked := append(prefix("search", uncheckedUA(golden, search)), prefix("grab", uncheckedUA(golden, grab))...)

	if *asJSON {
		out := map[string]any{
			"golden":        golden,
			"search":        search,
			"grab":          grab,
			"searchMatches": len(searchMiss) == 0,
			"grabMatches":   len(grabMiss) == 0,
			"mismatches":    append(prefix("search", searchMiss), prefix("grab", grabMiss)...),
			"notChecked":    notChecked,
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else {
		fmt.Printf("golden: %s (%s)\n", golden.CapturedFrom, golden.CapturedAt)
		reportLeg("search (Prowlarr)", golden.Search, search, searchMiss)
		reportLeg("grab   (Radarr)", golden.Grab, grab, grabMiss)
		for _, n := range notChecked {
			fmt.Printf("\nnot checked: %s\n", n)
		}
	}
	if len(searchMiss)+len(grabMiss) > 0 {
		if !*asJSON {
			fmt.Println("\nFINGERPRINT DRIFT — the proxy no longer matches golden. See chore-stealth-proxy-refresh.")
		}
		return errDrift
	}
	if !*asJSON {
		fmt.Println("\nOK — proxy fingerprint matches golden.")
	}
	return nil
}

func cmdCapture(args []string) error {
	fs := flag.NewFlagSet("capture", flag.ExitOnError)
	proxy := fs.String("proxy", "", "running stealth proxy base URL (required)")
	reflector := fs.String("reflector", "", "fingerprint reflector origin (required)")
	path := fs.String("path", "/api/all", "reflector path that returns the fingerprint JSON")
	out := fs.String("out", ".", "directory to write search.json and grab.json")
	_ = fs.Parse(args)
	if *proxy == "" || *reflector == "" {
		return errors.New("capture needs -proxy and -reflector")
	}
	for _, leg := range []struct{ name, file string }{{"search", "search.json"}, {"grab", "grab.json"}} {
		raw, err := captureLeg(*proxy, *reflector, *path, leg.name)
		if err != nil {
			return fmt.Errorf("%s leg: %w", leg.name, err)
		}
		dst := filepath.Join(*out, leg.file)
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote %s (%d bytes)\n", dst, len(raw))
	}
	return nil
}

func cmdUpdateGolden(args []string) error {
	fs := flag.NewFlagSet("update-golden", flag.ExitOnError)
	searchFiles := fs.String("search", "", "comma-separated search-leg reflector JSON files from a REAL instance (search-shaped request: Prowlarr search, or a Prowlarr/Radarr indexer test)")
	grabFiles := fs.String("grab", "", "comma-separated grab-leg reflector JSON files from a REAL Radarr NZB grab")
	label := fs.String("label", "", "capturedFrom label: versions, image and runtime of the real instance, and which legs were recaptured (required)")
	goldenPath := fs.String("golden", defaultGolden(), "reference fingerprint file to rewrite")
	p := addPathFlags(fs)
	_ = fs.Parse(args)
	if (*searchFiles == "" && *grabFiles == "") || *label == "" {
		return errors.New("update-golden needs -label and at least one of -search / -grab (a leg not given keeps its current golden values)")
	}
	g, err := loadGolden(*goldenPath)
	if err != nil && (*searchFiles == "" || *grabFiles == "") {
		return fmt.Errorf("a leg without captures keeps its golden values, but golden could not be read: %w", err)
	}
	oldSearch := g.Search
	for _, leg := range []struct {
		files string
		dst   *Leg
	}{{*searchFiles, &g.Search}, {*grabFiles, &g.Grab}} {
		if leg.files == "" {
			continue
		}
		var caps []Capture
		for _, file := range strings.Split(leg.files, ",") {
			raw, err := os.ReadFile(strings.TrimSpace(file))
			if err != nil {
				return err
			}
			c, err := extract(raw, p)
			if err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
			caps = append(caps, c)
		}
		updated, err := legFromCaptures(*leg.dst, caps)
		if err != nil {
			return fmt.Errorf("%s: %w", leg.files, err)
		}
		if updated.AkamaiH2 == "" && leg.dst.AkamaiH2 != "" {
			fmt.Fprintf(os.Stderr, "warning: %s has no Akamai fingerprint; the leg no longer pins one\n", leg.files)
		}
		*leg.dst = updated
		uaOS := ""
		for _, c := range caps {
			if uaOS = userAgentOS(c.UserAgent); uaOS != "" {
				break
			}
		}
		// A leg whose captures carry no User-Agent (a reflector that does not
		// echo it) keeps the OS another leg or the old golden set. Plain-HTTP
		// captures have no JA4 and are refused by extract; see the README for
		// the grab leg's hand-edited JA4H.
		if uaOS != "" {
			g.UserAgentOS = uaOS
		}
	}
	if g.UserAgentOS == "" {
		fmt.Fprintln(os.Stderr, "warning: no capture reports a User-Agent; golden has no userAgentOS and verify skips the OS check")
	}
	// The proxy presents one TLS stack on both legs. A grab leg that matched
	// the old search leg follows a recaptured search leg, or it would report
	// drift for good (a real TLS grab capture is rarely at hand).
	if *searchFiles != "" && *grabFiles == "" && g.Grab.JA4 == oldSearch.JA4 && g.Grab.AkamaiH2 == oldSearch.AkamaiH2 {
		g.Grab.JA4, g.Grab.JA4Resumed, g.Grab.AkamaiH2 = g.Search.JA4, g.Search.JA4Resumed, g.Search.AkamaiH2
	} else if *searchFiles != "" && *grabFiles == "" && g.Grab.JA4 != g.Search.JA4 {
		fmt.Fprintln(os.Stderr, "warning: the grab leg's JA4 differs from the new search leg's and was kept; recapture the grab leg")
	}
	shareResumedJA4(&g)
	g.CapturedFrom = *label
	g.CapturedAt = time.Now().UTC().Format("2006-01-02")
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*goldenPath, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s from %s\n", *goldenPath, *label)
	return nil
}

// shareResumedJA4 gives a leg without a resumed JA4 the other leg's when both
// legs present the same full JA4: the proxy's search and grab share one TLS
// stack, so a session resumed on the grab leg looks like one on the search leg.
func shareResumedJA4(g *Golden) {
	if g.Search.JA4 != g.Grab.JA4 {
		return
	}
	if g.Grab.JA4Resumed == "" {
		g.Grab.JA4Resumed = g.Search.JA4Resumed
	}
	if g.Search.JA4Resumed == "" {
		g.Search.JA4Resumed = g.Grab.JA4Resumed
	}
}

// legFromCaptures builds a golden leg from captures of a real instance: the full
// handshake gives JA4, JA4H and Akamai, a resumed one (pre_shared_key) the
// resumed JA4. Without a resumed capture the old resumed JA4 is kept only when
// the full JA4 did not change.
func legFromCaptures(old Leg, caps []Capture) (Leg, error) {
	var full, resumed *Capture
	for i := range caps {
		switch {
		case caps[i].Resumed && resumed == nil:
			resumed = &caps[i]
		case !caps[i].Resumed && full == nil:
			full = &caps[i]
		}
	}
	if full == nil {
		return Leg{}, errors.New("no full-handshake capture (all captures resumed a TLS session); capture a first connection")
	}
	for _, c := range caps {
		if c.Resumed {
			if c.JA4 != resumed.JA4 {
				return Leg{}, fmt.Errorf("resumed captures disagree: %s vs %s", resumed.JA4, c.JA4)
			}
		} else if c.JA4 != full.JA4 || ja4hPrefix(c.JA4H) != ja4hPrefix(full.JA4H) || c.AkamaiH2 != full.AkamaiH2 {
			return Leg{}, fmt.Errorf("full-handshake captures disagree: %s/%s vs %s/%s", full.JA4, full.JA4H, c.JA4, c.JA4H)
		}
	}
	if full.JA4H == "" {
		return Leg{}, errors.New("capture has no JA4H and no echoed headers to compute it from")
	}
	leg := Leg{JA4: full.JA4, JA4HPrefix: ja4hPrefix(full.JA4H), AkamaiH2: full.AkamaiH2}
	switch {
	case resumed != nil:
		leg.JA4Resumed = resumed.JA4
	case full.JA4 == old.JA4:
		leg.JA4Resumed = old.JA4Resumed
	}
	return leg, nil
}

// cmdFromArrLog extracts reflector responses from a Prowlarr/Radarr debug log.
// Pointing a real instance at the reflector as a Newznab indexer (base URL the
// reflector, API path its JSON endpoint, a dummy API key) and testing it makes
// the instance fetch the reflector's fingerprint of its own request; the
// response fails to parse as Newznab and the debug log keeps it as
// "ContentSample: {...}". That is the only place a real instance's fingerprint
// becomes visible, and what update-golden needs.
func cmdFromArrLog(args []string) error {
	fs := flag.NewFlagSet("from-arr-log", flag.ExitOnError)
	logPath := fs.String("log", "", "Prowlarr/Radarr debug log (e.g. /config/logs/radarr.debug.txt) (required)")
	out := fs.String("out", ".", "directory for real-1.json, real-2.json, ...")
	p := addPathFlags(fs)
	_ = fs.Parse(args)
	if *logPath == "" {
		return errors.New("from-arr-log needs -log")
	}
	raw, err := os.ReadFile(*logPath)
	if err != nil {
		return err
	}
	docs := reflectorSamples(string(raw), p)
	if len(docs) == 0 {
		return errors.New("no reflector response found in the log; was the indexer test run with the debug log level, against the reflector?")
	}
	for i, doc := range docs {
		c, _ := extract(doc, p)
		dst := filepath.Join(*out, fmt.Sprintf("real-%d.json", i+1))
		if err := os.WriteFile(dst, doc, 0o644); err != nil {
			return err
		}
		fmt.Printf("%s  JA4 %s%s  JA4H %s  H2 %s  UA %q\n", dst, c.JA4, map[bool]string{true: " (resumed)"}[c.Resumed], dash(c.JA4H), dash(c.AkamaiH2), c.UserAgent)
	}
	return nil
}

// reflectorSamples returns every JSON body logged as "ContentSample: {...}"
// that reads as a reflector response (it carries a JA4).
func reflectorSamples(log string, p *pathFlags) [][]byte {
	var out [][]byte
	const marker = "ContentSample: "
	for rest := log; ; {
		i := strings.Index(rest, marker)
		if i < 0 {
			return out
		}
		rest = rest[i+len(marker):]
		end := jsonObjectEnd(rest)
		if end < 0 {
			continue
		}
		doc := []byte(rest[:end])
		if _, err := extract(doc, p); err == nil {
			out = append(out, doc)
			rest = rest[end:]
		} // else a truncated or foreign sample: rescan from the next marker
	}
}

// jsonObjectEnd returns the length of the JSON object s starts with, or -1.
func jsonObjectEnd(s string) int {
	if !strings.HasPrefix(s, "{") {
		return -1
	}
	depth, inString, escaped := 0, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case inString:
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

var errDrift = errors.New("fingerprint drift")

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
