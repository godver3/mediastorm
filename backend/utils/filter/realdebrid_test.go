package filter

import (
	"strings"
	"testing"
)

func TestRealDebridFilenameRules(t *testing.T) {
	if err := ValidateTerms([]string{RealDebridRestrictedReleaseTerm + "=10"}); err != nil {
		t.Fatal(err)
	}
	terms := CompileTerms([]string{RealDebridRestrictedReleaseTerm + "=10"})
	tests := []struct {
		name    string
		blocked bool
	}{
		// Exact-case WEB strings.
		{"WEB-DL", true},
		{"WEB.x264", true},
		{"WEB.H264", true},
		{"WEB-DLRip", true},
		{"prefixWEB.H264suffix", true},
		{"web-dl", false},
		{"Web-Dl", false},
		{"WEB-dl", false},
		{"WEB.h264", false},
		{"web.H264", false},
		{"Web.H264", false},
		{"wEB.H264", false},
		{"web.x264", false},
		{"Web.x264", false},
		{"WEB.X264", false},
		// Any-case strings.
		{"WEBRip", true},
		{"webrip", true},
		{"WEBRIP", true},
		{"BDRip", true},
		{"bdrip", true},
		{"HDRip", true},
		{"hdrip", true},
		{"DVDRip", true},
		{"dvdrip", true},
		{"PreDVDRip", true},
		{"WEBRip 1080p", true},
		{"HDTV.x264", true},
		{"hdtv.x264", true},
		{"HDTV.X264", true},
		{"HDTV.XviD", true},
		{"HDTV.xvid", true},
		{"HDTV.XVID", true},
		{"BluRay.x264", true},
		{"bluray.x264", true},
		{"BLURAY.X264", true},
		{"1080p.BluRay.DTS", true},
		{"2160p.BluRay.DTS-HD", true},
		{"1080p.bluray.dts", true},
		// Separator must match exactly.
		{"WEB.DL", false},
		{"WEBDL", false},
		{"WEB DL", false},
		{"WEB_DL", false},
		{"WEB-Rip", false},
		{"BD-Rip", false},
		{"HD-Rip", false},
		{"DVD-Rip", false},
		{"BluRay-x264", false},
		{"BluRay-DTS", false},
		{"WEB-x264", false},
		{"WEB-h264", false},
		{"WEB H264", false},
		{"WEB_H264", false},
		{"HDTV-x264", false},
		{"HDTV x264", false},
		// BluRay.DTS needs a resolution right before it.
		{"Phone.Booth.2002.BluRay.DTS-HD.MA.5.1", false},
		{"REMUX.BluRay.DTS", false},
		{"BluRay.1080p.DTS", false},
		// Other pairs RD accepts.
		{"WEB.H.264", false},
		{"HDTV.H.264", false},
		{"HDTV.h264", false},
		{"HDTV.H264", false},
		{"WEB.Line.H264", false},
		{"WEB.x265", false},
		{"WEB.H265", false},
		{"WEB.XviD", false},
		{"WEB.AVC", false},
		{"HDTV.x265", false},
		{"BluRay.h264", false},
		{"BluRay.XviD", false},
		{"BluRay.x265", false},
		{"BRRip.x264", false},
		{"HDTVRip.x264", false},
		{"BDRemux", false},
		{"2160p.UHD.BluRay.REMUX.DV.TrueHD.Atmos", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, title := range []string{tt.name, "Movie.2026.1080p." + tt.name + "-GROUP.mkv", "[GRP] Movie [" + tt.name + " 1080p].txt"} {
				if got := MatchesAnyTerm(title, terms); got != tt.blocked {
					t.Errorf("MatchesAnyTerm(%q) = %t, want %t", title, got, tt.blocked)
				}
				weight, _ := SumMatchedWeights(title, terms)
				wantWeight := 0
				if tt.blocked {
					wantWeight = 10
				}
				if weight != wantWeight {
					t.Errorf("SumMatchedWeights(%q) = %d, want %d", title, weight, wantWeight)
				}
			}
		})
	}

	// The RD preset must not change normal user terms' case-insensitive behavior.
	if !MatchesAnyTerm("web-dl", CompileTerms([]string{"WEB-DL"})) ||
		!MatchesAnyTerm("web.h264", CompileTerms([]string{`/WEB\.H264/`})) {
		t.Fatal("ordinary user terms should remain case-insensitive")
	}
	for _, name := range []string{"WEB-DL", "WEB.x264", "WEB.H264"} {
		if MatchesAnyTerm(strings.ToLower(name), terms) {
			t.Errorf("lowercase %q should pass", name)
		}
	}
}
