package datastore

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestEscapeURLUserinfoKeepsRawAtInPassword(t *testing.T) {
	cases := []struct {
		name, in         string
		user, pass, host string
		port             uint16
		database         string
	}{
		{"raw at in password", "postgres://mediastorm:p@ss@postgres:5432/mediastorm?sslmode=disable", "mediastorm", "p@ss", "postgres", 5432, "mediastorm"},
		{"several raw ats", "postgresql://u:a@b@c@db/app", "u", "a@b@c", "db", 5432, "app"},
		{"raw at in user", "postgres://me@corp:secret@db:6543/app", "me@corp", "secret", "db", 6543, "app"},
		{"mixed escaped and raw", "postgres://u:p%3Aq@r@db/app", "u", "p:q@r", "db", 5432, "app"},
		{"no path", "postgres://u:p@q@db:5433", "u", "p@q", "db", 5433, ""},
		{"already escaped", "postgres://u:p%40ss@db/app", "u", "p@ss", "db", 5432, "app"},
		{"plain", "postgres://u:pass@db/app", "u", "pass", "db", 5432, "app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := pgxpool.ParseConfig(escapeURLUserinfo(tc.in))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			c := cfg.ConnConfig
			if c.User != tc.user || c.Password != tc.pass || c.Host != tc.host || c.Port != tc.port || c.Database != tc.database {
				t.Fatalf("got user=%q pass=%q host=%q port=%d db=%q", c.User, c.Password, c.Host, c.Port, c.Database)
			}
		})
	}
}

func TestEscapeURLUserinfoLeavesOtherInputsAlone(t *testing.T) {
	for _, in := range []string{
		"postgres://u:pass@db/app",
		"postgres://u:p%40ss@db/app",
		"postgres://db/app",
		"host=db user=u password=p@ss@x dbname=app",
		"mysql://u:p@ss@db/app",
		"postgres://u:p%zz@x@db/app",
		"postgres://u:pass@db/app?options=a@b",
	} {
		if got := escapeURLUserinfo(in); got != in {
			t.Errorf("escapeURLUserinfo(%q) = %q, want it unchanged", in, got)
		}
	}
}
