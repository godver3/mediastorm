package handlers

import "testing"

// Channel numbers come from tvg-chno (or an HDHomeRun lineup's
// channel-number); anything that is not a number is left out.
func TestParseM3UPlaylistChannelNumbers(t *testing.T) {
	playlist := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"one\" tvg-chno=\"7\",One\nhttp://example.test/1.ts\n" +
		"#EXTINF:-1 channel-number=\"2.1\",Two\nhttp://example.test/2.ts\n" +
		"#EXTINF:-1 tvg-chno=\"abc\",Three\nhttp://example.test/3.ts\n" +
		"#EXTINF:-1,Four\nhttp://example.test/4.ts\n"
	got := parseM3UPlaylist(playlist)
	want := []string{"7", "2.1", "", ""}
	if len(got) != len(want) {
		t.Fatalf("got %d channels, want %d", len(got), len(want))
	}
	for i, ch := range got {
		if ch.Number != want[i] {
			t.Errorf("%s: number = %q, want %q", ch.Name, ch.Number, want[i])
		}
	}
}
