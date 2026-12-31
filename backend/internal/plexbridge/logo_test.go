package plexbridge

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"novastream/internal/jellyfinbridge/dto"
)

// Plex Web loads a guide's logos without a token; their paths carry a
// signature instead, which no other path of the bridge opens.
func TestChannelLogosNeedNoToken(t *testing.T) {
	s := newTestServer(t)
	var pic bytes.Buffer
	png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 16, 9)))
	s.core.handle("GET /items/"+channelGUID+"/images/primary", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(pic.Bytes())
	})
	logo := s.channelThumb(nil, channelGUID, "tag1")
	if !strings.HasPrefix(logo, "/livetv/logos/"+text(s.ids.num(channelGUID))+"/") {
		t.Fatalf("logo path %q", logo)
	}
	if s.channelThumb(nil, channelGUID, "tag2") == logo {
		t.Fatal("a new picture keeps the path")
	}

	s.anonymous = true
	if got := s.get("GET", logo); got.Code != http.StatusOK || got.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("the logo without a token: %d %s", got.Code, got.Header().Get("Content-Type"))
	}
	forged := logo[:strings.LastIndexByte(logo, '/')+1] + strings.Repeat("0", 24)
	other := "/livetv/logos/" + text(s.ids.num(filmGUID)) + logo[strings.Index(logo[len("/livetv/logos/"):], "/")+len("/livetv/logos/"):]
	for _, bad := range []string{forged, other, "/library/metadata/" + text(s.ids.num(channelGUID)) + "/thumb/1"} {
		if got := s.get("GET", bad); got.Code == http.StatusOK {
			t.Fatalf("%s opens without a token", bad)
		}
	}
	s.anonymous = false

	// Apps that scale it get it through the photo transcoder.
	if got := s.get("GET", "/photo/:/transcode?width=64&height=64&url="+url.QueryEscape(logo)); got.Code != http.StatusOK {
		t.Fatalf("the logo through the photo transcoder: %d", got.Code)
	}

	// A programme without a picture of its own carries its channel's logo.
	start, end := time.Now(), time.Now().Add(time.Hour)
	programme := s.programmeNode(nil, dto.BaseItemDto{ID: "prog1", Name: "News", ChannelID: channelGUID, ImageTags: map[string]string{dto.ImagePrimary: "tag1"},
		ChannelPrimaryImageTag: "tag1", StartDate: &start, EndDate: &end})
	if got := programme.get("thumb"); got != logo {
		t.Fatalf("the programme's thumb is %v, want the logo %s", got, logo)
	}

	// Plex Web loads a logo as the guide names it, from app.plex.tv: it is an
	// address on the server as the client reached it.
	if got := s.channelThumb(httptest.NewRequest("GET", "https://10-0-0-2.abc.plex.direct:32400/", nil), channelGUID, "tag1"); got != "https://10-0-0-2.abc.plex.direct:32400"+logo {
		t.Fatalf("the logo over TLS is %q", got)
	}
	channel := dto.BaseItemDto{ID: channelGUID, Name: "Lab", Type: dto.KindTvChannel, ImageTags: map[string]string{dto.ImagePrimary: "tag1"}}
	s.core.answer("GET /livetv/channels", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{channel}})
	s.core.answer("GET /livetv/programs", dto.QueryResult[dto.BaseItemDto]{Items: []dto.BaseItemDto{{ID: "prog2", Name: "News", ChannelID: channelGUID,
		ChannelPrimaryImageTag: "tag1", StartDate: &start, EndDate: &end}}})
	for _, path := range []string{"/" + epgID + "/lineups/dvr/channels", "/" + epgID + "/grid?type=1,4"} {
		if body := s.get("GET", path).Body.String(); !strings.Contains(body, "\"http://example.com"+logo+"\"") {
			t.Fatalf("%s does not name the logo by the server's address:\n%.600s", path, body)
		}
	}

	// The key outlives a restart, so cached guides keep their logos.
	dir := t.TempDir()
	if a, b := logoKey(dir), logoKey(dir); !bytes.Equal(a, b) || len(a) != 32 {
		t.Fatal("the key is not kept")
	}
}
