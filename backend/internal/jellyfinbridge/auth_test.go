package jellyfinbridge

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"novastream/config"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

func TestParseAuthorizationLikeJellyfin(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   clientInfo
		ok     bool
	}{
		{"quotes inside a quoted value", `MediaBrowser Client="Swiftfin", Device="Bob's "Big" iPad", Token="t"`, clientInfo{Client: "Swiftfin", Device: `Bob's "Big" iPad`, Token: "t"}, true},
		{"trailing backslash", `MediaBrowser Client="JMP", Device="C:\dev\", DeviceId="abc", Token="t"`, clientInfo{Client: "JMP", Device: `C:\dev\`, DeviceID: "abc", Token: "t"}, true},
		{"backslash is an ordinary character", `MediaBrowser Device="a\b", DeviceId="x\y"`, clientInfo{Device: `a\b`, DeviceID: `x\y`}, true},
		{"comma inside quotes", `MediaBrowser Device="Kitchen, left", Token="t"`, clientInfo{Device: "Kitchen, left", Token: "t"}, true},
		{"spaces around separators", `MediaBrowser  Client = "Web" ,Token="t" , `, clientInfo{Client: "Web", Token: "t"}, true},
		{"keys in another case", `mediabrowser client="Web", TOKEN="t"`, clientInfo{Client: "Web", Token: "t"}, true},
		{"parts without a value are skipped", `MediaBrowser RequiresAuth, Token="t"`, clientInfo{Token: "t"}, true},
		{"the last of equal keys counts", `MediaBrowser Token="t", Token="u"`, clientInfo{Token: "u"}, true},
		{"the exact case counts before another case", `MediaBrowser Token="t", token="u"`, clientInfo{Token: "t"}, true},
		{"unterminated quote", `MediaBrowser Client="Web", Token="t`, clientInfo{Client: "Web", Token: "t"}, true},
		{"unquoted values", `MediaBrowser Client=Web, Token=abc==`, clientInfo{Client: "Web", Token: "abc=="}, true},
		{"plus is a space in URL-encoded values", `MediaBrowser Device="Living+Room%21"`, clientInfo{Device: "Living Room!"}, true},
		{"invalid escape stays as sent", `MediaBrowser Device="100%"`, clientInfo{Device: "100%"}, true},
		{"scheme only", `MediaBrowser`, clientInfo{}, false},
		{"other scheme", `Bearer abc`, clientInfo{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseAuthorization(tc.header)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("got %+v ok=%v, want %+v ok=%v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestRequestClientInfoEmbyHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/Items", nil)
	req.Header.Set("X-Emby-Client", "Emby Theater")
	req.Header.Set("X-Emby-Device-Name", "Living%20Room")
	req.Header.Set("X-Emby-Device-Id", "emby-1")
	req.Header.Set("X-Emby-Client-Version", "3.0")
	req.Header.Set("X-Emby-Token", "tok")
	want := clientInfo{Client: "Emby Theater", Device: "Living Room", DeviceID: "emby-1", Version: "3.0", Token: "tok"}
	if got := requestClientInfo(req); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// The Authorization header wins over the separate headers, field by field.
	req.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Web", DeviceId="web-1", Token="auth-tok"`)
	want = clientInfo{Client: "Jellyfin Web", Device: "Living Room", DeviceID: "web-1", Version: "3.0", Token: "auth-tok"}
	if got := requestClientInfo(req); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestDuplicateAuthorizationKeysDoNotLockOut(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	tok := h.login("Living Room", "alice-pass")
	for _, header := range []string{
		`MediaBrowser Client="Web", DeviceId="dev1", Token="stale", Token="` + tok + `"`,
		`MediaBrowser Client="Web", DeviceId="dev1", Token="` + tok + `", token="stale"`,
		`MediaBrowser Client="Web", Device="C:\dev\", DeviceId="dev1", Token="` + tok + `"`,
	} {
		req := httptest.NewRequest(http.MethodGet, "/Users/Me", nil)
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", header, rec.Code)
		}
	}
}

// loginOn signs in from a device with the given DeviceId ("" sends none).
func (h *harness) loginOn(deviceID, username, password string) dto.AuthenticationResult {
	h.t.Helper()
	raw, _ := json.Marshal(map[string]string{"Username": username, "Pw": password})
	req := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", bytes.NewReader(raw))
	auth := `MediaBrowser Client="Jellyfin Android TV", Device="Shield", Version="0.19.4"`
	if deviceID != "" {
		auth += `, DeviceId="` + deviceID + `"`
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("login %q on %q: status %d: %s", username, deviceID, rec.Code, rec.Body.String())
	}
	return decode[dto.AuthenticationResult](h.t, rec)
}

func (h *harness) tokenValid(token string) bool {
	h.t.Helper()
	return h.do(http.MethodGet, "/Users/Me", token, nil).Code == http.StatusOK
}

func TestSignInReplacesTheDevicesOlderTokens(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	first := h.loginOn("tv-1", "Living Room", "alice-pass").AccessToken
	otherDevice := h.loginOn("phone-1", "Living Room", "alice-pass").AccessToken
	otherProfile := h.loginOn("tv-1", "bob/Kids", "bob-pass").AccessToken
	second := h.loginOn("tv-1", "Living Room", "alice-pass").AccessToken

	if h.tokenValid(first) {
		t.Fatal("the device's older token still works after a new sign-in")
	}
	for name, tok := range map[string]string{"new token": second, "other device": otherDevice, "other profile on the device": otherProfile} {
		if !h.tokenValid(tok) {
			t.Fatalf("%s was signed out", name)
		}
	}
	session, err := h.sessions.ValidateScoped(second, models.SessionScopeJellyfin)
	if err != nil {
		t.Fatal(err)
	}
	if session.ClientID != "jellyfin-tv-1" {
		t.Fatalf("session ClientID = %q, want the sign-in DeviceId", session.ClientID)
	}

	// Without a DeviceId there is no device to replace tokens on.
	anonymous := h.loginOn("", "Living Room", "alice-pass").AccessToken
	h.loginOn("", "Living Room", "alice-pass")
	if !h.tokenValid(anonymous) || !h.tokenValid(second) {
		t.Fatal("a sign-in without DeviceId signed out other sessions")
	}
}

func TestConcurrentSignInsOnOneDeviceKeepATokenValid(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	for round := 0; round < 20; round++ {
		tokens := make([]string, 2)
		var wg sync.WaitGroup
		for i := range tokens {
			wg.Add(1)
			go func() {
				defer wg.Done()
				raw, _ := json.Marshal(map[string]string{"Username": "Living Room", "Pw": "alice-pass"})
				req := httptest.NewRequest(http.MethodPost, "/Users/AuthenticateByName", bytes.NewReader(raw))
				req.Header.Set("Authorization", `MediaBrowser Client="Android TV", Device="Shield", DeviceId="tv-race", Version="0.19.4"`)
				rec := httptest.NewRecorder()
				h.handler.ServeHTTP(rec, req)
				var res dto.AuthenticationResult
				_ = json.Unmarshal(rec.Body.Bytes(), &res)
				tokens[i] = res.AccessToken
			}()
		}
		wg.Wait()
		valid := 0
		for _, tok := range tokens {
			if _, err := h.sessions.ValidateScoped(tok, models.SessionScopeJellyfin); err == nil {
				valid++
			}
		}
		if valid == 0 {
			t.Fatalf("round %d: both concurrent sign-ins ended with revoked tokens", round)
		}
	}
}

// quickConnect signs in through Quick Connect from a client that sends
// deviceID with the initiate and the sign-in, approved with approver.
func (h *harness) quickConnect(deviceID, approver string) *httptest.ResponseRecorder {
	h.t.Helper()
	send := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", `MediaBrowser Client="Android TV", Device="Shield", DeviceId="`+deviceID+`", Version="0.19.4"`)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, req)
		return rec
	}
	start := decode[dto.QuickConnectResult](h.t, send("/QuickConnect/Initiate", nil))
	if ok := decode[bool](h.t, h.do(http.MethodPost, "/QuickConnect/Authorize?code="+start.Code, approver, nil)); !ok {
		h.t.Fatal("authorize failed")
	}
	return send("/Users/AuthenticateWithQuickConnect", map[string]string{"Secret": start.Secret})
}

func TestQuickConnectReplacesTokensOfTheSameDeviceIdOnly(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{QuickConnect: true})
	approver := h.login("Living Room", "alice-pass")
	signIn := func(deviceID string) string {
		t.Helper()
		res := decode[dto.AuthenticationResult](t, h.quickConnect(deviceID, approver))
		if res.SessionInfo == nil || res.SessionInfo.DeviceID != deviceID || res.SessionInfo.Client != "Android TV" {
			t.Fatalf("quick connect SessionInfo = %+v", res.SessionInfo)
		}
		return res.AccessToken
	}

	// Android TV starts every Quick Connect sign-in with a new random
	// DeviceId (and uses yet another one afterwards), so its Quick Connect
	// tokens are never replaced.
	tv1 := signIn("4f9c1a52-random-1")
	tv2 := signIn("9b07e3d1-random-2")
	if !h.tokenValid(tv1) || !h.tokenValid(tv2) {
		t.Fatal("a Quick Connect sign-in with a new DeviceId signed out another one")
	}

	// A client that keeps its DeviceId replaces its older token.
	web1 := signIn("web-stable")
	web2 := signIn("web-stable")
	if h.tokenValid(web1) || !h.tokenValid(web2) {
		t.Fatal("quick connect did not replace the device's older token")
	}
	if !h.tokenValid(approver) || !h.tokenValid(tv2) {
		t.Fatal("another device was signed out")
	}
}

// kotlinRequired lists the fields jellyfin-sdk-kotlin declares non-null
// without a default in SessionInfoDto and PlayerStateInfo (the value types
// and non-nullable lists of Jellyfin's DTOs); a missing one makes the SDK
// throw while decoding the sign-in answer.
var kotlinRequired = map[string][]string{
	"SessionInfo": {"PlayableMediaTypes", "UserId", "LastActivityDate", "LastPlaybackCheckIn", "IsActive",
		"SupportsMediaControl", "SupportsRemoteControl", "HasCustomDeviceName", "SupportedCommands"},
	"PlayState": {"CanSeek", "IsPaused", "IsMuted", "RepeatMode", "PlaybackOrder"},
}

func assertKotlinDecodable(t *testing.T, body []byte) {
	t.Helper()
	var res struct {
		SessionInfo map[string]json.RawMessage
	}
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatal(err)
	}
	var playState map[string]json.RawMessage
	if err := json.Unmarshal(res.SessionInfo["PlayState"], &playState); err != nil {
		t.Fatalf("SessionInfo.PlayState: %v", err)
	}
	for object, fields := range map[string]map[string]json.RawMessage{"SessionInfo": res.SessionInfo, "PlayState": playState} {
		for _, field := range kotlinRequired[object] {
			if v, ok := fields[field]; !ok || string(v) == "null" {
				t.Errorf("%s.%s is missing or null", object, field)
			}
		}
	}
	var times struct {
		LastPlaybackCheckIn, LastActivityDate time.Time
	}
	if err := json.Unmarshal(mustJSON(t, res.SessionInfo), &times); err != nil {
		t.Fatalf("SessionInfo dates: %v", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSignInAnswersDecodeInTheKotlinSDK(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{QuickConnect: true})
	rec := h.do(http.MethodPost, "/Users/AuthenticateByName", "", map[string]string{"Username": "Living Room", "Pw": "alice-pass"})
	if rec.Code != http.StatusOK {
		t.Fatalf("password sign-in: status %d", rec.Code)
	}
	assertKotlinDecodable(t, rec.Body.Bytes())
	if !strings.Contains(rec.Body.String(), `"LastPlaybackCheckIn":"0001-01-01T00:00:00Z"`) {
		t.Fatalf("LastPlaybackCheckIn is not the zero time Jellyfin sends without playback: %s", rec.Body.String())
	}

	approver := decode[dto.AuthenticationResult](t, rec).AccessToken
	rec = h.quickConnect("tv-qc", approver)
	if rec.Code != http.StatusOK {
		t.Fatalf("quick connect sign-in: status %d", rec.Code)
	}
	assertKotlinDecodable(t, rec.Body.Bytes())
}

func TestAuthenticationResultHasSessionInfo(t *testing.T) {
	h := newHarness(t, config.JellyfinBridgeSettings{})
	res := h.loginOn("tv-1", "Living Room", "alice-pass")
	info := res.SessionInfo
	if info == nil {
		t.Fatal("AuthenticationResult has no SessionInfo")
	}
	if info.UserID != res.User.ID || info.DeviceID != "tv-1" || info.DeviceName != "Shield" ||
		info.Client != "Jellyfin Android TV" || info.ApplicationVersion != "0.19.4" || info.ServerID != res.ServerID || info.ID == "" {
		t.Fatalf("SessionInfo = %+v", info)
	}
	// The same session as /Sessions reports for the token.
	req := httptest.NewRequest(http.MethodGet, "/Sessions", nil)
	req.Header.Set("Authorization", `MediaBrowser Client="Jellyfin Android TV", Device="Shield", DeviceId="tv-1", Version="0.19.4", Token="`+res.AccessToken+`"`)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	sessions := decode[[]dto.SessionInfoDto](t, rec)
	if len(sessions) != 1 || sessions[0].ID != info.ID {
		t.Fatalf("/Sessions = %+v, want session %s", sessions, info.ID)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(h.do(http.MethodPost, "/Users/AuthenticateByName", "", map[string]string{"Username": "Living Room", "Pw": "alice-pass"}).Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"User", "SessionInfo", "AccessToken", "ServerId"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("AuthenticationResult lacks %s: %v", key, raw)
		}
	}
}
