package handlers

import (
	"net/url"
	"testing"
)

func TestLiveStartTimeshiftRequest(t *testing.T) {
	cases := []struct {
		query              string
		forcing, ifSession bool
	}{
		{"", false, false},
		{"timeshift=1", true, false},
		{"sessionTimeshift=1", false, true},
		{"timeshift=true&sessionTimeshift=true", true, true},
		{"sessionTimeshift=0", false, false},
	}
	for _, tc := range cases {
		q, _ := url.ParseQuery(tc.query)
		forcing, ifSession := liveStartTimeshiftRequest(q)
		if forcing != tc.forcing || ifSession != tc.ifSession {
			t.Errorf("%q: got (%v, %v), want (%v, %v)", tc.query, forcing, ifSession, tc.forcing, tc.ifSession)
		}
	}
}
