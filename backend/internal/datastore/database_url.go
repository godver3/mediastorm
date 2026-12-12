package datastore

import (
	"net/url"
	"strings"
)

// escapeURLUserinfo percent-encodes the user and password of a postgres://
// URL whose authority contains more than one '@'.
//
// pgx up to 5.10 parsed connection URLs with net/url, which ends the userinfo
// at the last '@'. Since 5.11 pgx follows libpq and ends it at the first
// one, so DATABASE_URL=postgres://user:p@ss@host/db (what docker-compose
// builds from an unescaped POSTGRES_PASSWORD) would make "ss@host" the host
// and the database unreachable. Splitting at the last '@' here keeps such
// URLs working as they did. Anything else, including keyword/value DSNs and
// URLs pgx would reject anyway, is returned unchanged.
func escapeURLUserinfo(databaseURL string) string {
	scheme, rest, ok := strings.Cut(databaseURL, "://")
	if !ok || (!strings.EqualFold(scheme, "postgres") && !strings.EqualFold(scheme, "postgresql")) {
		return databaseURL
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	authority, tail := rest[:end], rest[end:]
	at := strings.LastIndex(authority, "@")
	if at < 0 || strings.Count(authority, "@") < 2 {
		return databaseURL
	}
	userinfo, hosts := authority[:at], authority[at+1:]

	rawUser, rawPass, hasPass := strings.Cut(userinfo, ":")
	user, err := url.PathUnescape(rawUser)
	if err != nil {
		return databaseURL
	}
	info := url.User(user)
	if hasPass {
		pass, err := url.PathUnescape(rawPass)
		if err != nil {
			return databaseURL
		}
		info = url.UserPassword(user, pass)
	}
	return scheme + "://" + info.String() + "@" + hosts + tail
}
