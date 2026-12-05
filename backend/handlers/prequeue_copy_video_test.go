package handlers

import (
	"path/filepath"
	"reflect"
	"testing"

	"novastream/config"
	"novastream/models"
)

func TestCopyOnlyVideoCodecs(t *testing.T) {
	mgr := config.NewManager(filepath.Join(t.TempDir(), "settings.json"))
	settings := config.DefaultSettings()
	settings.Transmux.DisableVideoTranscoding = true
	if err := mgr.Save(settings); err != nil {
		t.Fatal(err)
	}
	h := &PrequeueHandler{configManager: mgr}
	if got := h.copyOnlyVideoCodecs([]string{"HEVC", "h264", "vp9", "h264"}); !reflect.DeepEqual(got, []string{"h264", "hevc"}) {
		t.Fatalf("codecs = %v", got)
	}
	if got := h.copyOnlyVideoCodecs(nil); got != nil {
		t.Fatalf("undeclared codecs = %v", got)
	}
	settings.Transmux.DisableVideoTranscoding = false
	if err := mgr.Save(settings); err != nil {
		t.Fatal(err)
	}
	if got := h.copyOnlyVideoCodecs([]string{"h264"}); got != nil {
		t.Fatalf("with transcoding on = %v", got)
	}
}

func TestCopyVideoScope(t *testing.T) {
	scope := copyVideoScope("scope_abc", []string{"h264", "hevc"})
	if scope != "scope_abc|copyvideo:h264,hevc" || copyVideoScope("scope_abc", nil) != "scope_abc" {
		t.Fatalf("scope = %q", scope)
	}
	for in, want := range map[string][]string{
		scope:                 {"h264", "hevc"},
		scope + "|preset:p1":  {"h264", "hevc"},
		"scope_abc":           nil,
		"scope_abc|preset:p1": nil,
	} {
		if got := copyVideoCodecsInScope(in); !reflect.DeepEqual(got, want) {
			t.Errorf("copyVideoCodecsInScope(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestVideoPlayableAsCopy(t *testing.T) {
	browser := []string{"h264", "hevc"}
	for _, tc := range []struct {
		probe models.VideoFullResult
		ok    bool
	}{
		{models.VideoFullResult{VideoCodec: "h264", VideoPixFmt: "yuv420p", VideoProfile: "High"}, true},
		{models.VideoFullResult{VideoCodec: "hevc", VideoPixFmt: "yuv420p10le", VideoProfile: "Main 10"}, true},
		{models.VideoFullResult{VideoCodec: "vc1", VideoPixFmt: "yuv420p", VideoProfile: "Advanced"}, false},
		{models.VideoFullResult{VideoCodec: "mpeg2video", VideoPixFmt: "yuv420p"}, false},
		{models.VideoFullResult{VideoCodec: "av1", VideoPixFmt: "yuv420p10le"}, false}, // not declared
		{models.VideoFullResult{VideoCodec: "h264", VideoPixFmt: "yuv420p10le", VideoProfile: "High 10"}, false},
		{models.VideoFullResult{VideoCodec: "hevc", VideoPixFmt: "yuv422p10le", VideoProfile: "Rext"}, false},
	} {
		if err := videoPlayableAsCopy(&tc.probe, browser); (err == nil) != tc.ok {
			t.Errorf("videoPlayableAsCopy(%s %s %s) = %v, want ok=%v", tc.probe.VideoCodec, tc.probe.VideoPixFmt, tc.probe.VideoProfile, err, tc.ok)
		}
	}
	if videoPlayableAsCopy(nil, browser) == nil {
		t.Error("nil probe passed")
	}
}
