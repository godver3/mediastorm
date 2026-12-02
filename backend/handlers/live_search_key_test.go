package handlers

import "testing"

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
