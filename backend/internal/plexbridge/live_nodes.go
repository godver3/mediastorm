package plexbridge

import (
	"net/http"
	"net/url"
	"time"
)

// What apps are told about live sessions and the recordings behind them.

// recorder describes the recording: apps seek within its offsets.
func (l *live) recorder() *node {
	began, from, to := l.recorded()
	return el("TranscodeSession").set("key", "/transcode/sessions/"+l.id).set("throttled", false).set("complete", false).set("progress", -1).set("size", -1).
		set("speed", 1).set("error", false).set("duration", 7200000).set("context", "static").set("videoDecision", "copy").set("audioDecision", "copy").
		set("protocol", "hls").set("container", "mpegts").set("videoCodec", "*").set("audioCodec", "*").set("audioChannels", 2).
		set("transcodeHwRequested", false).set("transcodeHwFullPipeline", false).
		set("timeStamp", stamp(began)).set("maxOffsetAvailable", to).set("minOffsetAvailable", from)
}

// stamp writes a time as seconds with fractions.
func stamp(t time.Time) float64 { return float64(t.UnixMilli()) / 1000 }

// liveNode is the item an app plays. Its streams are what a conversion sends:
// what the channel itself sends is only known to the core. Its times are the
// programme's: Plex Web offers to watch from its start when the recording
// reaches back that far.
func (s *Server) liveNode(l *live) *node {
	begins, ends := l.created, l.created.Add(5*time.Minute)
	if a := l.airing; a != nil {
		begins, ends = *a.StartDate, *a.EndDate
	}
	id := func(what string) string { return text(s.ids.brief("live:" + l.id + what)) }
	part := el("Part").set("id", id("")).set("container", "mpegts").set("key", l.key()+"/"+url.PathEscape(l.session)+"/index.m3u8?offset=-1.000000").set("protocol", "hls").add(
		el("Stream").set("id", id(":v")).set("streamType", 1).set("codec", "h264").set("index", 0).set("displayTitle", "H.264").set("extendedDisplayTitle", "H.264"),
		el("Stream").set("id", id(":a")).set("streamType", 2).set("selected", true).set("codec", "aac").set("index", 1).set("channels", 2).
			set("displayTitle", "Unknown (AAC Stereo)").set("extendedDisplayTitle", "Unknown (AAC Stereo)"))
	media := el("Media").set("id", id("")).set("audioChannels", 2).set("audioCodec", "aac").set("videoCodec", "h264").set("container", "mpegts").
		set("channelIdentifier", s.channelKey(l.channel)).set("beginsAt", begins.Unix()).set("endsAt", ends.Unix()).
		set("onAir", true).set("origin", "livetv").set("protocol", "hls").set("uuid", l.id).add(part)
	n := &node{xml: "Video", json: "Metadata"}
	return n.set("ratingKey", id("")).set("guid", "plex://livetv/session/"+l.id).set("type", "clip").set("title", l.channel.Name).set("grandparentTitle", "Live TV").
		set("summary", "").set("index", 1).set("addedAt", l.created.Unix()).set("key", l.key()).set("live", true).add(media)
}

func (s *Server) operationNode(l *live) *node {
	id := l.operation(s)
	item := s.liveNode(l)
	item.all("Media")[0].add(l.recorder())
	item.add(l.recorder().one()) // where Plex Web reads it
	return el("MediaGrabOperation").set("rolling", true).set("mediaSubscriptionID", s.ids.brief("live:"+l.id)).set("mediaIndex", 0).set("id", id).
		set("key", "/media/grabbers/operations/"+url.PathEscape(id)).set("grabberIdentifier", "tv.plex.grabbers.hdhomerun").set("grabberProtocol", "livetv").
		set("percent", -1).set("currentSize", 0).set("deviceID", dvrKey).set("status", "inprogress").set("provider", epgID).add(item.one())
}

func (s *Server) handleLives(w http.ResponseWriter, r *http.Request) {
	c := container()
	want := pathVar(r, "id")
	for _, l := range s.lives.of(who(r)) {
		if want == "" || l.id == want {
			n := s.liveNode(l)
			n.all("Media")[0].add(l.recorder())
			c.add(n)
		}
	}
	if want != "" && len(c.kids) == 0 {
		fail(w, http.StatusNotFound)
		return
	}
	reply(w, r, c)
}

func (s *Server) handleOperations(w http.ResponseWriter, r *http.Request) {
	want := pathVar(r, "id")
	c := container()
	var hit *live
	for _, l := range s.lives.of(who(r)) {
		if want == "" || l.operation(s) == want {
			hit = l
			c.add(s.operationNode(l))
		}
	}
	switch {
	case want != "" && hit == nil:
		fail(w, http.StatusNotFound)
	case r.Method == http.MethodDelete:
		s.release(r, hit)
		done(w)
	default:
		reply(w, r, c)
	}
}
