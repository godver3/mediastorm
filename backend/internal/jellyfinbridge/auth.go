package jellyfinbridge

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"novastream/internal/auth"
	"novastream/models"
)

// clientInfo is what Jellyfin clients describe about themselves in the
// MediaBrowser authorization header.
type clientInfo struct {
	Client   string
	Device   string
	DeviceID string
	Version  string
	Token    string
}

// parseAuthorization parses `MediaBrowser Client="x", Device="y", Token="z"`
// (scheme MediaBrowser or Emby) the way Jellyfin does: a quote opens or
// closes a value, a comma outside quotes ends it, backslashes are ordinary
// characters (the legacy web client sends device names unescaped), and
// values are URL-decoded (the Kotlin SDK encodes them). Keys match in their
// exact case first, as Jellyfin's lookup does, then in any case; of several
// equal keys the last counts, as in Jellyfin.
func parseAuthorization(header string) (clientInfo, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return clientInfo{}, false
	}
	scheme, rest, found := strings.Cut(header, " ")
	if !found {
		return clientInfo{}, false
	}
	switch strings.ToLower(scheme) {
	case "mediabrowser", "emby":
	default:
		return clientInfo{}, false
	}
	params := authParams(rest)
	return clientInfo{
		Client:   params.get("Client"),
		Device:   params.get("Device"),
		DeviceID: params.get("DeviceId"),
		Version:  params.get("Version"),
		Token:    params.get("Token"),
	}, true
}

type authParam struct{ key, value string }

type authParamList []authParam

// get returns the last value of key in its exact case, else the last value
// of key in any case.
func (l authParamList) get(key string) string {
	for i := len(l) - 1; i >= 0; i-- {
		if l[i].key == key {
			return l[i].value
		}
	}
	for i := len(l) - 1; i >= 0; i-- {
		if strings.EqualFold(l[i].key, key) {
			return l[i].value
		}
	}
	return ""
}

// authParams splits `key=value, key="quoted, value"` into its parts. Parts
// without "=" are skipped, as Jellyfin does.
func authParams(s string) authParamList {
	var parts []string
	start, quoted := 0, false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])

	var params authParamList
	for _, part := range parts {
		key, value, ok := strings.Cut(part, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"`)
		if decoded, err := url.QueryUnescape(value); err == nil {
			value = decoded
		}
		params = append(params, authParam{key: key, value: value})
	}
	return params
}

// fill sets the fields info lacks from other.
func (info *clientInfo) fill(other clientInfo) {
	for _, f := range []struct{ dst, src *string }{
		{&info.Client, &other.Client},
		{&info.Device, &other.Device},
		{&info.DeviceID, &other.DeviceID},
		{&info.Version, &other.Version},
		{&info.Token, &other.Token},
	} {
		if *f.dst == "" {
			*f.dst = *f.src
		}
	}
}

// identityHeader reads one of the separate X-Emby-* identity headers, which
// Emby-style clients may send URL-encoded.
func identityHeader(r *http.Request, name string) string {
	value := strings.TrimSpace(r.Header.Get(name))
	if decoded, err := url.PathUnescape(value); err == nil {
		value = decoded
	}
	return value
}

// requestClientInfo collects client identity and the access token from every
// place Jellyfin and Emby clients put them: the Authorization header, then
// X-Emby-Authorization, the separate X-Emby-* headers and the query.
func requestClientInfo(r *http.Request) clientInfo {
	info, _ := parseAuthorization(r.Header.Get("Authorization"))
	if alt, ok := parseAuthorization(r.Header.Get("X-Emby-Authorization")); ok {
		info.fill(alt)
	}
	token := strings.TrimSpace(r.Header.Get("X-Emby-Token"))
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("X-MediaBrowser-Token"))
	}
	info.fill(clientInfo{
		Client:   identityHeader(r, "X-Emby-Client"),
		Device:   identityHeader(r, "X-Emby-Device-Name"),
		DeviceID: identityHeader(r, "X-Emby-Device-Id"),
		Version:  identityHeader(r, "X-Emby-Client-Version"),
		Token:    token,
	})
	if info.Token == "" {
		q := r.URL.Query()
		for _, key := range []string{"ApiKey", "api_key", "apiKey", "apikey", "token"} {
			if v := strings.TrimSpace(q.Get(key)); v != "" {
				info.Token = v
				break
			}
		}
	}
	if info.DeviceID == "" {
		info.DeviceID = strings.TrimSpace(r.URL.Query().Get("deviceId"))
	}
	return info
}

// principal is the authenticated caller of a bridge request.
type principal struct {
	Session models.Session
	Profile models.User
	Client  clientInfo
	// onePerEpisode: another bridge's caller that lists a file holding
	// several episodes once per episode (Caller.OneItemPerEpisode).
	onePerEpisode bool
	// liveBacklog: another bridge's caller whose live tunes keep the source's
	// DVR backlog (Caller.LiveBacklog).
	liveBacklog bool
	// timersOwnRule: another bridge's caller for whom a programme is recorded
	// by one rule only (Caller.TimersOwnRule).
	timersOwnRule bool
}

type principalKey struct{}

func withPrincipal(r *http.Request, p *principal) *http.Request {
	ctx := context.WithValue(r.Context(), principalKey{}, p)
	// Mirror the main API's auth context so mediastorm handlers invoked
	// in-process see an authenticated account.
	ctx = context.WithValue(ctx, auth.ContextKeyAccountID, p.Session.AccountID)
	ctx = context.WithValue(ctx, auth.ContextKeyIsMaster, p.Session.IsMaster)
	ctx = context.WithValue(ctx, auth.ContextKeySession, p.Session)
	return r.WithContext(ctx)
}

func principalFrom(r *http.Request) *principal {
	p, _ := r.Context().Value(principalKey{}).(*principal)
	return p
}

// authenticate resolves the request's token into a principal. Only
// bridge-scoped sessions are accepted: a normal mediastorm token is not a
// Jellyfin token, and a bridge token never works on the main API.
func (s *Server) authenticate(r *http.Request) (*principal, bool) {
	if p, ok := callerPrincipal(r); ok {
		return p, true // another bridge's client (core.go)
	}
	info := requestClientInfo(r)
	if info.Token == "" || s.deps.Sessions == nil {
		return nil, false
	}
	session, err := s.deps.Sessions.ValidateScoped(info.Token, models.SessionScopeJellyfin)
	if err != nil {
		return nil, false
	}
	if s.deps.Accounts != nil && s.deps.Accounts.IsExpired(session.AccountID) {
		return nil, false
	}
	profile, ok := s.deps.Users.Get(session.ScopeResource)
	if !ok || !s.deps.Users.BelongsToAccount(profile.ID, session.AccountID) {
		return nil, false
	}
	return &principal{Session: session, Profile: profile, Client: info}, true
}
