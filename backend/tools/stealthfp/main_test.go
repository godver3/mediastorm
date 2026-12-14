package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"novastream/config"
)

func reflectorJSON(ja4, ja4h, akamai string) string {
	return `{"tls":{"ja4":"` + ja4 + `"},"ja4h":"` + ja4h + `","http2":{"akamai_fingerprint":"` + akamai + `"}}`
}

func defaultPaths() *pathFlags {
	return &pathFlags{ja4: "tls.ja4", ja4h: "ja4h", akamai: "http2.akamai_fingerprint", ua: "user_agent"}
}

func TestExtract(t *testing.T) {
	raw := []byte(reflectorJSON("t13d1113h2_c5d436628c5c_2bdf419a9709",
		"ge20nn040000_c076be715af6_000000000000_000000000000",
		"2:0;4:65535|67043329|0|m,s,a,p"))
	c, err := extract(raw, defaultPaths())
	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if c.JA4 != "t13d1113h2_c5d436628c5c_2bdf419a9709" {
		t.Errorf("JA4 = %q", c.JA4)
	}
	if !strings.HasPrefix(c.JA4H, "ge20nn040000_c076be715af6") {
		t.Errorf("JA4H = %q", c.JA4H)
	}
	if c.AkamaiH2 != "2:0;4:65535|67043329|0|m,s,a,p" {
		t.Errorf("Akamai = %q", c.AkamaiH2)
	}
}

func TestExtractMissingJA4IsError(t *testing.T) {
	if _, err := extract([]byte(`{"tls":{}}`), defaultPaths()); err == nil {
		t.Fatal("expected error for missing JA4")
	}
	if _, err := extract([]byte(`not json`), defaultPaths()); err == nil {
		t.Fatal("expected error for non-JSON")
	}
}

func TestJA4HPrefix(t *testing.T) {
	got := ja4hPrefix("ge20nn040000_c076be715af6_000000000000_000000000000")
	if got != "ge20nn040000_c076be715af6" {
		t.Errorf("ja4hPrefix = %q", got)
	}
	if got := ja4hPrefix("single"); got != "single" {
		t.Errorf("ja4hPrefix(single) = %q", got)
	}
}

func TestVerifyLeg(t *testing.T) {
	g := Leg{JA4: "ja4golden", JA4HPrefix: "ge20nn040000_abc", AkamaiH2: "2:0;4:65535"}
	ok := Capture{JA4: "ja4golden", JA4H: "ge20nn040000_abc_zzz_yyy", AkamaiH2: "2:0;4:65535"}
	if miss := verifyLeg(g, ok); len(miss) != 0 {
		t.Errorf("expected match, got %v", miss)
	}
	bad := Capture{JA4: "ja4other", JA4H: "ge20nn999999_abc", AkamaiH2: "2:0;4:1"}
	if miss := verifyLeg(g, bad); len(miss) != 3 {
		t.Errorf("expected 3 mismatches, got %v", miss)
	}
	// Golden that pins no Akamai tolerates a capture without one.
	gNoAk := Leg{JA4: "x", JA4HPrefix: "p"}
	if miss := verifyLeg(gNoAk, Capture{JA4: "x", JA4H: "p_rest"}); len(miss) != 0 {
		t.Errorf("expected match without akamai, got %v", miss)
	}
}

func TestLoadGoldenFromRepo(t *testing.T) {
	g, err := loadGolden("golden.json")
	if err != nil {
		t.Fatalf("loadGolden: %v", err)
	}
	if g.Search.JA4 != "t13d1113h2_c5d436628c5c_2bdf419a9709" {
		t.Errorf("search JA4 = %q", g.Search.JA4)
	}
	if !strings.HasPrefix(g.Grab.JA4HPrefix, "ge20nn020000_") {
		t.Errorf("grab JA4H prefix = %q", g.Grab.JA4HPrefix)
	}
	if g.CapturedFrom == "" || g.CapturedAt == "" {
		t.Error("golden missing provenance")
	}
}

// TestVerifyThroughFakeProxy drives both legs through an httptest server that
// stands in for the proxy+reflector: it returns the Prowlarr fingerprint for a
// search (t=search) and the Radarr one for a grab (t=get), matching golden.json.
func TestVerifyThroughFakeProxy(t *testing.T) {
	g, err := loadGolden("golden.json")
	if err != nil {
		t.Fatalf("loadGolden: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-FP-Upstream") == "" {
			t.Errorf("missing X-FP-Upstream header")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("t") == "get" {
			_, _ = w.Write([]byte(reflectorJSON(g.Grab.JA4, g.Grab.JA4HPrefix+"_000_000", g.Grab.AkamaiH2)))
			return
		}
		_, _ = w.Write([]byte(reflectorJSON(g.Search.JA4, g.Search.JA4HPrefix+"_000_000", g.Search.AkamaiH2)))
	}))
	defer srv.Close()

	searchRaw, grabRaw, err := obtain(srv.URL, "https://reflector.invalid", "/api/all", "", "")
	if err != nil {
		t.Fatalf("obtain: %v", err)
	}
	search, err := extract(searchRaw, defaultPaths())
	if err != nil {
		t.Fatalf("extract search: %v", err)
	}
	grab, err := extract(grabRaw, defaultPaths())
	if err != nil {
		t.Fatalf("extract grab: %v", err)
	}
	if miss := verifyLeg(g.Search, search); len(miss) != 0 {
		t.Errorf("search drift: %v", miss)
	}
	if miss := verifyLeg(g.Grab, grab); len(miss) != 0 {
		t.Errorf("grab drift: %v", miss)
	}

	// A drifted proxy (wrong JA4) must be caught.
	drift := Capture{JA4: "t13d1113h2_different_0000000000", JA4H: g.Search.JA4HPrefix + "_x", AkamaiH2: g.Search.AkamaiH2}
	if miss := verifyLeg(g.Search, drift); len(miss) == 0 {
		t.Error("expected drift to be caught")
	}
}

// The fixtures are tls.peet.ws responses to a real Radarr 7.0.3.10918
// (LinuxServer.io image, alpine 3.24.4, OpenSSL 3.5.10, .NET 10.0.15) testing
// it as a Newznab indexer, taken from its debug log with from-arr-log and
// trimmed to the fields stealthfp reads: a first connection and a resumed one.
func TestExtractRealRadarrCapture(t *testing.T) {
	full := mustExtractFile(t, "testdata/radarr-7.0.3-full.json")
	if full.JA4 != "t13d1113h2_c5d436628c5c_2bdf419a9709" || full.Resumed {
		t.Errorf("full handshake = %+v", full)
	}
	// peet.ws reports no JA4H; it is computed from the echoed HEADERS frame.
	if full.JA4H != "ge20nn040000_c076be715af6_000000000000_000000000000" {
		t.Errorf("computed JA4H = %q", full.JA4H)
	}
	if full.UserAgent != "Radarr/7.0.3.10918 (alpine 3.24.4)" || full.AkamaiH2 != "2:0;4:65535|67043329|0|m,s,a,p" {
		t.Errorf("UA/Akamai = %q / %q", full.UserAgent, full.AkamaiH2)
	}
	resumed := mustExtractFile(t, "testdata/radarr-7.0.3-resumed.json")
	if !resumed.Resumed || resumed.JA4 != "t13d1114h2_c5d436628c5c_ad30a7ab7733" {
		t.Errorf("resumed handshake = %+v", resumed)
	}
}

func mustExtractFile(t *testing.T, path string) Capture {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := extract(raw, defaultPaths())
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return c
}

func TestComputeJA4HCookieRefererLanguage(t *testing.T) {
	doc := map[string]any{
		"method": "POST", "http_version": "HTTP/1.1",
		"http1": map[string]any{"headers": []any{
			"Host: example.org", "Accept-Language: en-US,en;q=0.9", "Referer: https://x",
			"Cookie: b=2; a=1", "User-Agent: x",
		}},
	}
	got := computeJA4H(doc)
	want := "po11cr03enus_" + hash12([]string{"Host", "Accept-Language", "User-Agent"}) + "_" +
		hash12([]string{"a", "b"}) + "_" + hash12([]string{"a=1", "b=2"})
	if got != want {
		t.Errorf("computeJA4H = %q, want %q", got, want)
	}
	if computeJA4H(map[string]any{"tls": map[string]any{}}) != "" {
		t.Error("no echoed headers must give no JA4H")
	}
}

func TestVerifyLegAcceptsResumedJA4(t *testing.T) {
	g := Leg{JA4: "full", JA4Resumed: "resumed", JA4HPrefix: "p"}
	if miss := verifyLeg(g, Capture{JA4: "resumed", JA4H: "p_x"}); len(miss) != 0 {
		t.Errorf("resumed JA4 rejected: %v", miss)
	}
	if miss := verifyLeg(g, Capture{JA4: "other", JA4H: "p_x"}); len(miss) != 1 {
		t.Errorf("unknown JA4 accepted: %v", miss)
	}
}

func TestVerifyUA(t *testing.T) {
	g := Golden{UserAgentOS: "alpine 3.24.4"}
	if miss := verifyUA(g, "Radarr/", Capture{UserAgent: "Radarr/7.0.3.10918 (alpine 3.24.7)"}); len(miss) != 0 {
		t.Errorf("patch-level OS difference rejected: %v", miss)
	}
	if miss := verifyUA(g, "Radarr/", Capture{UserAgent: "Radarr/7.0.3.10918 (ubuntu 24.04)"}); len(miss) != 1 {
		t.Errorf("OS that doesn't ship the JA4's OpenSSL accepted: %v", miss)
	}
	if miss := verifyUA(g, "Prowlarr/", Capture{UserAgent: "Radarr/7.0.3.10918 (alpine 3.24.4)"}); len(miss) != 1 {
		t.Errorf("wrong product on the leg accepted: %v", miss)
	}
	if miss := verifyUA(g, "Prowlarr/", Capture{}); miss != nil {
		t.Errorf("capture without UA judged: %v", miss)
	}
}

func TestReflectorSamplesFromArrLog(t *testing.T) {
	raw, err := os.ReadFile("testdata/radarr.debug.txt")
	if err != nil {
		t.Fatal(err)
	}
	docs := reflectorSamples(string(raw), defaultPaths())
	if len(docs) != 2 {
		t.Fatalf("samples = %d, want 2", len(docs))
	}
	first, _ := extract(docs[0], defaultPaths())
	second, _ := extract(docs[1], defaultPaths())
	if first.Resumed || !second.Resumed {
		t.Errorf("resumption flags = %v, %v", first.Resumed, second.Resumed)
	}
}

func TestUpdateGoldenFromRealCaptures(t *testing.T) {
	src, err := os.ReadFile("golden.json")
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "golden.json")
	var before Golden
	_ = json.Unmarshal(src, &before)
	before.Search.JA4Resumed, before.UserAgentOS = "", ""
	b, _ := json.Marshal(before)
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
	err = cmdUpdateGolden([]string{"-golden", dst, "-label", "test",
		"-search", "testdata/radarr-7.0.3-resumed.json,testdata/radarr-7.0.3-full.json"})
	if err != nil {
		t.Fatalf("update-golden: %v", err)
	}
	g, err := loadGolden(dst)
	if err != nil {
		t.Fatal(err)
	}
	if g.Search.JA4 != "t13d1113h2_c5d436628c5c_2bdf419a9709" || g.Search.JA4Resumed != "t13d1114h2_c5d436628c5c_ad30a7ab7733" ||
		g.Search.JA4HPrefix != "ge20nn040000_c076be715af6" || g.UserAgentOS != "alpine 3.24.4" {
		t.Errorf("updated golden = %+v", g)
	}
	// The grab leg has no captures: it keeps its values and, sharing the search
	// leg's full JA4, takes over its resumed one.
	wantGrab := before.Grab
	wantGrab.JA4Resumed = g.Search.JA4Resumed
	if g.Grab != wantGrab {
		t.Errorf("grab leg = %+v, want %+v", g.Grab, wantGrab)
	}
	if _, err := legFromCaptures(Leg{}, []Capture{{JA4: "x", Resumed: true}}); err == nil {
		t.Error("a leg from resumed captures only must be refused")
	}
}

// The default identities live in three places that must say the same, and
// their OS must be the reference stack's (it ships the OpenSSL behind the JA4).
func TestUserAgentCopiesAgree(t *testing.T) {
	g, err := loadGolden("golden.json")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"Prowlarr": config.DefaultProwlarrUserAgent, "Radarr": config.DefaultRadarrUserAgent}
	for product, ua := range want {
		if releaseLine(userAgentOS(ua)) != releaseLine(g.UserAgentOS) {
			t.Errorf("%s: OS is not the reference stack's %q", ua, g.UserAgentOS)
		}
		if !strings.HasPrefix(ua, product+"/") {
			t.Errorf("default %s User-Agent is %q", product, ua)
		}
	}
	// The standalone proxy's fallbacks: the code literals, not the comments.
	program, err := os.ReadFile("../stealthproxy/Program.cs")
	if err != nil {
		t.Fatal(err)
	}
	for env, product := range map[string]string{"FP_PROWLARR_UA": "Prowlarr", "FP_RADARR_UA": "Radarr"} {
		m := regexp.MustCompile(`GetEnvironmentVariable\("` + env + `"\) \?\? "([^"]*)"`).FindSubmatch(program)
		if m == nil || string(m[1]) != want[product] {
			t.Errorf("Program.cs %s fallback = %q, want %q", env, m, want[product])
		}
	}
	admin, err := os.ReadFile("../../handlers/admin_ui_settings_schema_sources.go")
	if err != nil {
		t.Fatal(err)
	}
	for product, ua := range want {
		if !strings.Contains(string(admin), ua) {
			t.Errorf("admin UI does not show the default %s User-Agent %q", product, ua)
		}
		if others := regexp.MustCompile(product+`/[0-9.]+ \([^)]*\)`).FindAllString(string(admin), -1); len(others) == 0 {
			t.Errorf("admin UI names no %s User-Agent", product)
		} else {
			for _, s := range others {
				if s != ua {
					t.Errorf("admin UI shows %q, not the default %q", s, ua)
				}
			}
		}
	}
}

// verifyFiles writes a search and a grab reflector answer and runs verify on
// them against golden.
func verifyFiles(t *testing.T, golden, search, grab string) error {
	t.Helper()
	dir := t.TempDir()
	s, gr := filepath.Join(dir, "search.json"), filepath.Join(dir, "grab.json")
	if err := os.WriteFile(s, []byte(search), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gr, []byte(grab), 0o644); err != nil {
		t.Fatal(err)
	}
	return cmdVerify([]string{"-golden", golden, "-search", s, "-grab", gr, "-json"})
}

func TestCmdVerifyExitClasses(t *testing.T) {
	raw, err := os.ReadFile("testdata/radarr-7.0.3-full.json")
	if err != nil {
		t.Fatal(err)
	}
	// The fixture is a real Radarr indexer test, i.e. the search-leg shape.
	search := strings.ReplaceAll(string(raw), "Radarr/7.0.3.10918", "Prowlarr/3.1.0.5799")
	c := mustExtractFile(t, "testdata/radarr-7.0.3-full.json")

	g, err := loadGolden("golden.json")
	if err != nil {
		t.Fatal(err)
	}
	g.Grab = g.Search // grab compared with the same search-shaped capture
	b, _ := json.Marshal(g)
	matching := filepath.Join(t.TempDir(), "golden.json")
	if err := os.WriteFile(matching, b, 0o644); err != nil {
		t.Fatal(err)
	}
	grab := string(raw) // Radarr UA on the grab leg
	if err := verifyFiles(t, matching, search, grab); err != nil {
		t.Fatalf("matching captures: %v", err)
	}

	// The real golden's grab leg has another header set: drift, exit 1.
	if err := verifyFiles(t, "golden.json", search, grab); !errors.Is(err, errDrift) {
		t.Fatalf("grab with search headers: err = %v, want drift", err)
	}
	// A Radarr User-Agent on the search leg is drift too.
	if err := verifyFiles(t, matching, string(raw), grab); !errors.Is(err, errDrift) {
		t.Fatalf("Radarr UA on the search leg: err = %v, want drift", err)
	}
	// Unreadable input is a setup error (exit 2), not drift.
	if err := cmdVerify([]string{"-golden", matching, "-search", "missing.json", "-grab", "missing.json"}); err == nil || errors.Is(err, errDrift) {
		t.Fatalf("missing files: err = %v, want a non-drift error", err)
	}
	if c.UserAgent == "" {
		t.Fatal("fixture has no User-Agent; the UA checks above would be skipped")
	}
}

func TestUncheckedUA(t *testing.T) {
	g := Golden{UserAgentOS: "alpine 3.24.4"}
	if got := uncheckedUA(g, Capture{}); len(got) != 1 || !strings.Contains(got[0], "User-Agent") {
		t.Errorf("no UA reported: %v", got)
	}
	if got := uncheckedUA(Golden{}, Capture{UserAgent: "Radarr/7 (alpine 3.24.4)"}); len(got) != 1 || !strings.Contains(got[0], "OS") {
		t.Errorf("no golden OS: %v", got)
	}
	if got := uncheckedUA(g, Capture{UserAgent: "Radarr/7 (alpine 3.24.4)"}); got != nil {
		t.Errorf("everything checked: %v", got)
	}
}

func TestLoadGoldenNeedsJA4HPrefixes(t *testing.T) {
	g, err := loadGolden("golden.json")
	if err != nil {
		t.Fatal(err)
	}
	g.Grab.JA4HPrefix = ""
	b, _ := json.Marshal(g)
	p := filepath.Join(t.TempDir(), "golden.json")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadGolden(p); err == nil {
		t.Fatal("golden without a grab JA4H prefix was accepted")
	}
}

// Recapturing only the search leg: the grab leg, which shared the old TLS
// fingerprint, follows the new one; a grab capture without a User-Agent does
// not clear the OS the search capture set.
func TestUpdateGoldenSearchOnlyMovesSharedGrabFingerprint(t *testing.T) {
	g, err := loadGolden("golden.json")
	if err != nil {
		t.Fatal(err)
	}
	g.Search.JA4, g.Grab.JA4 = "t13d0000h2_old_old", "t13d0000h2_old_old"
	g.Search.JA4Resumed, g.Grab.JA4Resumed = "", ""
	g.Search.AkamaiH2, g.Grab.AkamaiH2 = "old", "old"
	b, _ := json.Marshal(g)
	dst := filepath.Join(t.TempDir(), "golden.json")
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdUpdateGolden([]string{"-golden", dst, "-label", "test",
		"-search", "testdata/radarr-7.0.3-full.json,testdata/radarr-7.0.3-resumed.json"}); err != nil {
		t.Fatal(err)
	}
	got, err := loadGolden(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got.Grab.JA4 != got.Search.JA4 || got.Grab.AkamaiH2 != got.Search.AkamaiH2 || got.Grab.JA4Resumed != got.Search.JA4Resumed {
		t.Errorf("grab leg did not follow the search leg: %+v vs %+v", got.Grab, got.Search)
	}
	if got.Grab.JA4HPrefix != g.Grab.JA4HPrefix {
		t.Errorf("grab JA4H prefix changed: %q", got.Grab.JA4HPrefix)
	}

	// A grab-leg capture without a User-Agent keeps the OS.
	raw, err := os.ReadFile("testdata/radarr-7.0.3-full.json")
	if err != nil {
		t.Fatal(err)
	}
	noUA := strings.ReplaceAll(string(raw), "user-agent: Radarr/7.0.3.10918 (alpine 3.24.4)", "x-test: 1")
	noUA = strings.ReplaceAll(noUA, `"user_agent": "Radarr/7.0.3.10918 (alpine 3.24.4)",`, "")
	if c, err := extract([]byte(noUA), defaultPaths()); err != nil || c.UserAgent != "" {
		t.Fatalf("capture without a User-Agent still has one: %q, %v", c.UserAgent, err)
	}
	grabFile := filepath.Join(t.TempDir(), "grab.json")
	if err := os.WriteFile(grabFile, []byte(noUA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdUpdateGolden([]string{"-golden", dst, "-label", "test", "-grab", grabFile}); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadGolden(dst); got.UserAgentOS != "alpine 3.24.4" {
		t.Errorf("userAgentOS = %q after a capture without a User-Agent", got.UserAgentOS)
	}
}

func TestJA4HLanguage(t *testing.T) {
	for in, want := range map[string]string{"en-US,en;q=0.9": "enus", "en,fr": "en00", "de;q=0.8": "de00", "*": "2a00", "": "0000", "zh-Hant-TW": "zhha"} {
		if got := ja4hLanguage(in); got != want {
			t.Errorf("ja4hLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestComputeJA4HHTTP2(t *testing.T) {
	var many []any
	for i := 0; i < 120; i++ {
		many = append(many, fmt.Sprintf("x-h%d: v", i))
	}
	doc := map[string]any{"http2": map[string]any{"sent_frames": []any{
		map[string]any{"frame_type": "SETTINGS"},
		map[string]any{"frame_type": "HEADERS", "headers": append([]any{
			":method: GET", ":path: /", "cookie: z=1", "cookie: a=2", 42, "no-colon",
		}, many...)},
	}}}
	got := computeJA4H(doc)
	if !strings.HasPrefix(got, "ge20cn990000_") {
		t.Errorf("JA4H_a = %q (method from :method, h2, cookie, count capped at 99)", got)
	}
	if !strings.HasSuffix(got, "_"+hash12([]string{"a", "z"})+"_"+hash12([]string{"a=2", "z=1"})) {
		t.Errorf("cookie segments = %q", got)
	}
}

func TestJSONObjectEnd(t *testing.T) {
	s := `{"a":"}{\"","b":{"c":1}} trailing {`
	if got := jsonObjectEnd(s); s[:got] != `{"a":"}{\"","b":{"c":1}}` {
		t.Errorf("jsonObjectEnd = %d (%q)", got, s[:got])
	}
	if jsonObjectEnd(`{"open":`) != -1 || jsonObjectEnd(`x{}`) != -1 {
		t.Error("unterminated or non-object input must give -1")
	}
}

func TestReflectorSamplesSkipTruncated(t *testing.T) {
	raw, err := os.ReadFile("testdata/radarr.debug.txt")
	if err != nil {
		t.Fatal(err)
	}
	log := "ContentSample: {\"tls\":{\"ja4\":\"cut\n" + string(raw)
	if docs := reflectorSamples(log, defaultPaths()); len(docs) != 2 {
		t.Errorf("a truncated sample swallowed later ones: %d samples", len(docs))
	}
}

func TestFromArrLogWritesCaptures(t *testing.T) {
	dir := t.TempDir()
	if err := cmdFromArrLog([]string{"-log", "testdata/radarr.debug.txt", "-out", dir}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"real-1.json", "real-2.json"} {
		if c := mustExtractFile(t, filepath.Join(dir, n)); c.JA4 == "" {
			t.Errorf("%s: no JA4", n)
		}
	}
	if err := cmdFromArrLog([]string{"-log", "main.go", "-out", dir}); err == nil {
		t.Error("a log without reflector responses must fail")
	}
}

func TestLegFromCaptures(t *testing.T) {
	old := Leg{JA4: "full", JA4Resumed: "res-old"}
	full := Capture{JA4: "full", JA4H: "ge20nn_x_0_0"}
	if l, _ := legFromCaptures(old, []Capture{full}); l.JA4Resumed != "res-old" {
		t.Errorf("unchanged JA4 must keep the resumed one: %+v", l)
	}
	if l, _ := legFromCaptures(old, []Capture{{JA4: "new", JA4H: "a_b"}}); l.JA4Resumed != "" {
		t.Errorf("changed JA4 must drop the old resumed one: %+v", l)
	}
	if _, err := legFromCaptures(old, []Capture{full, {JA4: "other", JA4H: "ge20nn_x_0_0"}}); err == nil {
		t.Error("disagreeing full captures must be refused")
	}
	if _, err := legFromCaptures(old, []Capture{{JA4: "x"}}); err == nil {
		t.Error("a capture without JA4H must be refused")
	}
}

func TestGrabSharesResumedJA4(t *testing.T) {
	g, err := loadGolden("golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if g.Grab.JA4Resumed == "" || g.Grab.JA4Resumed != g.Search.JA4Resumed {
		t.Fatalf("grab resumed JA4 = %q", g.Grab.JA4Resumed)
	}
	resumedGrab := mustExtractFile(t, "testdata/radarr-7.0.3-resumed.json")
	resumedGrab.JA4H = g.Grab.JA4HPrefix + "_0_0"
	if miss := verifyLeg(g.Grab, resumedGrab); len(miss) != 0 {
		t.Errorf("a resumed session on the grab leg drifted: %v", miss)
	}
}

func TestUpdateGoldenPartialNeedsGolden(t *testing.T) {
	err := cmdUpdateGolden([]string{"-golden", filepath.Join(t.TempDir(), "missing.json"), "-label", "x",
		"-search", "testdata/radarr-7.0.3-full.json"})
	if err == nil {
		t.Error("a partial update without a readable golden must fail")
	}
}
