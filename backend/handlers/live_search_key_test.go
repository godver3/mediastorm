package handlers

import (
	"testing"
	"time"
)

func TestFilterLiveChannelsByTextIgnoresDictationPunctuation(t *testing.T) {
	channels := []LiveChannel{{ID: "1", Name: "US | TSN 1 HD"}, {ID: "2", Name: "CNN"}, {ID: "3", Name: "Premier League Replay 1 ᴴᴰ"}}
	for query, want := range map[string]string{
		"TSN": "1", "T. S. N.": "1", "t s n": "1", "TSN￼": "1", "tsn 1": "1", "replay 1 hd": "3",
	} {
		got := filterLiveChannelsByText(channels, query, nil, nil, 0)
		if len(got) != 1 || got[0].ID != want {
			t.Errorf("%q: got %+v", query, got)
		}
	}
	if got := filterLiveChannelsByText(channels, " . ", nil, nil, 0); len(got) != 3 {
		t.Errorf("punctuation-only query should not filter, got %d", len(got))
	}
}

type airingSearchEPG struct {
	fakeLiveEPGNowPlayingProvider
	airing map[string]string // tvg-id → a programme title later in the guide
}

func (a airingSearchEPG) ChannelsAiring(ids []string, _, _ time.Time, match func(string) bool) map[string]struct{} {
	found := map[string]struct{}{}
	for _, id := range ids {
		if title, ok := a.airing[id]; ok && match(title) {
			found[id] = struct{}{}
		}
	}
	return found
}

func TestFilterLiveChannelsByTextMatchesLaterProgrammes(t *testing.T) {
	channels := []LiveChannel{
		{ID: "1", Name: "NBC 4 New York", TvgID: "WNBC.us"},
		{ID: "2", Name: "CW 58", TvgID: "WNAB.us"},
		{ID: "3", Name: "CNN", TvgID: "CNN.us"},
	}
	epg := airingSearchEPG{airing: map[string]string{"WNBC.us": "Saturday Night Live", "WNAB.us": "Saturday Night Live", "CNN.us": "Newsroom"}}
	got := filterLiveChannelsByText(channels, "Saturday night", nil, epg, 0)
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
		t.Fatalf("got %+v, want NBC and CW", got)
	}
}
