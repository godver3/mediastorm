package plexbridge

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge"
	"novastream/internal/jellyfinbridge/dto"
	"novastream/models"
)

// Apps show functions by these attributes: what the bridge does not do must
// not be offered, and what it does must be.
func TestReportsWhatTheBridgeDoes(t *testing.T) {
	s := newTestServer(t)
	for _, path := range []string{"/", "/media/providers"} {
		root := s.tree("GET", path)
		for name, want := range map[string]string{
			"allowCameraUpload": "false", "allowChannelAccess": "false", "allowMediaDeletion": "false", "allowSync": "false", "audiobook": "false",
			"backgroundProcessing": "false", "companionProxy": "false", "diagnostics": "", "isDesktop": "false", "itemClusters": "false", "photoAutoTag": "false",
			"streamingBrainABRVersion": "0", "sync": "false", "updater": "false", "voiceSearch": "false", "transcoderLyrics": "false", "transcoderVideoRemuxOnly": "false",
			"myPlexSubscription": "false",
			"eventStream":        "true", "hubSearch": "true", "livetv": "7", "mediaProviders": "true", "multiuser": "true",
			"transcoderAudio": "true", "transcoderPhoto": "true", "transcoderSubtitles": "true", "transcoderVideo": "true",
			"ownerFeatures": "collections,home,livetv,server-manager,type-first", "version": Version,
		} {
			if _, sent := root.attrs[name]; !sent || root.str(name) != want {
				t.Errorf("%s: %s is %q (sent: %v), want %q", path, name, root.str(name), sent, want)
			}
		}
	}
	for _, p := range s.tree("GET", "/media/providers").list("MediaProvider") {
		for _, f := range p.list("Feature") {
			if f.str("type") == "manage" || f.str("type") == "subscribe" {
				t.Errorf("offers %s", f.str("type"))
			}
		}
	}
}

func TestWithoutFFmpegNothingIsConverted(t *testing.T) {
	s := newTestServer(t)
	s.deps.Converts = func() bool { return false }
	root := s.tree("GET", "/")
	for _, name := range []string{"transcoderAudio", "transcoderSubtitles", "transcoderVideo"} {
		if root.str(name) != "false" {
			t.Errorf("%s: %s", name, root.str(name))
		}
	}
	if root.str("transcoderPhoto") != "true" {
		t.Error("pictures are scaled without FFmpeg")
	}

	film := dto.BaseItemDto{ID: filmGUID, Name: "Film", Type: dto.KindMovie}
	s.core.answer("GET /items/"+filmGUID, film)
	s.core.answer("POST /items/"+filmGUID+"/playbackinfo", dto.PlaybackInfoResponse{MediaSources: []dto.MediaSourceInfo{{ID: filmGUID, Container: "mkv",
		MediaStreams: []dto.MediaStream{{Type: "Video", Codec: "h264"}, {Type: "Audio", Index: 1, Codec: "aac"}}}}})
	ask := "/video/:/transcode/universal/decision?protocol=hls&directPlay=0&directStream=1&session=x&path=/library/metadata/" + text(s.ids.num(filmGUID))
	if code := s.tree("GET", ask).str("generalDecisionCode"); code != "2000" {
		t.Errorf("without FFmpeg: decision %s, want 2000", code)
	}
	s.deps.Converts = nil
	if code := s.tree("GET", ask).str("generalDecisionCode"); code != "1001" {
		t.Errorf("with FFmpeg: decision %s, want 1001", code)
	}
}

func TestCountsConversions(t *testing.T) {
	s := newTestServer(t)
	for session, base := range map[string]string{"converted": "/videos/1/", "direct": "", "stopped": "/videos/2/"} {
		p := s.plays.open(visitor{Caller: jellyfinbridge.Caller{Profile: models.User{ID: "p1"}}}, session)
		p.base, p.state, p.touched = base, "playing", time.Now()
		if session == "stopped" {
			p.state = "stopped"
		}
	}
	if n := s.tree("GET", "/").attrs["transcoderActiveVideoSessions"]; n != json.Number("1") {
		t.Errorf("%v conversions, want 1", n)
	}
}

func TestMatches(t *testing.T) {
	s := newTestServer(t)
	num := func(n int) *int { return &n }
	const showGUID, epGUID = "50000000000000000000000000000001", "e0000000000000000000000000000001"
	s.core.handle("GET /items", func(w http.ResponseWriter, r *http.Request) {
		var res dto.QueryResult[dto.BaseItemDto]
		switch r.URL.Query().Get("IncludeItemTypes") {
		case dto.KindMovie:
			res.Items = []dto.BaseItemDto{{ID: filmGUID, Name: "Psycho", Type: dto.KindMovie, ProductionYear: num(1960), ProviderIDs: map[string]string{"Imdb": "tt0054215"}},
				{ID: channelGUID, Name: "Psycho", Type: dto.KindMovie, ProductionYear: num(1998)}}
		case dto.KindSeries:
			res.Items = []dto.BaseItemDto{{ID: showGUID, Name: "Show", Type: dto.KindSeries, ProductionYear: num(2010)}}
		}
		_ = json.NewEncoder(w).Encode(res)
	})
	s.core.answer("GET /shows/"+showGUID+"/episodes", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{
		{ID: epGUID, Name: "Pilot", Type: dto.KindEpisode, SeriesID: showGUID, ParentIndexNumber: num(1), IndexNumber: num(2)}}})
	for query, want := range map[string]string{
		"type=1&title=Psycho&year=1960":                      filmGUID,
		"type=1&title=psycho&year=1998":                      channelGUID,
		"type=1&title=Psycho&guid=imdb://tt0054215":          filmGUID,
		"type=1&title=Psycho":                                "", // two of them
		"type=1&title=Vertigo&year=1958":                     "",
		"type=1":                                             "",
		"type=2&title=Show":                                  showGUID,
		"type=4&grandparentTitle=Show&parentIndex=1&index=2": epGUID,
		"type=4&grandparentTitle=Show&parentIndex=1&index=3": "",
		"type=4&grandparentTitle=Show":                       "",
		"type=8&title=Show":                                  "",
	} {
		found := s.tree("GET", "/library/matches?"+query).list("Metadata")
		switch {
		case want == "" && len(found) != 0, want != "" && len(found) != 1:
			t.Errorf("%s: %d titles", query, len(found))
		case want != "" && (found[0].str("ratingKey") != text(s.ids.num(want)) || found[0].str("score") != "100"):
			t.Errorf("%s: %v", query, found[0].attrs)
		}
	}
}
