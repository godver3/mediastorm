package plexbridge

import (
	"net/http"
	"strings"

	"github.com/gorilla/mux"
)

// Who the server is and what it offers.

func (s *Server) handleIdentity(w http.ResponseWriter, r *http.Request) {
	reply(w, r, container().set("size", 0).set("apiVersion", "1.2.5").set("claimed", s.claimed()).set("machineIdentifier", s.machineID).set("version", Version))
}

// claimed reports whether the server belongs to a Plex account.
func (s *Server) claimed() bool { return s.link != nil && s.link.linked() }

// features are the abilities reported to apps. Only what the bridge really
// does is listed, and never a Plex Pass the account does not have.
const features = "collections,home,livetv,server-manager,type-first"

// hasPass reports whether the linked account has a Plex Pass.
func (s *Server) hasPass() bool {
	if s.link == nil {
		return false
	}
	_, pass, linked := s.link.owner()
	return linked && pass
}

// converts reports whether files can be converted for an app: that takes
// FFmpeg and HLS streaming, without which mediastorm plays files as they are.
func (s *Server) converts() bool { return s.deps.Converts == nil || s.deps.Converts() }

// converting counts the playbacks that are converted now.
func (s *Server) converting() (n int) {
	for _, p := range s.plays.active() {
		p.mu.Lock()
		if p.base != "" {
			n++
		}
		p.mu.Unlock()
	}
	return n
}

// about writes the attributes shared by / and /media/providers. Apps show or
// hide functions by them, so each says what the bridge does, not what a Plex
// server could: a function that is not there is named with false, as some apps
// take a missing attribute for true.
//
// Most functions are not switched here. Plex Web and the Android app derive
// them from the version alone (Version); what changes a library (editing,
// merging, artwork) they offer only where the provider has the feature
// "manage", which the bridge leaves out.
func (s *Server) about(c *node) *node {
	signedIn, owner, pass, linked := "none", "", false, false
	if s.link != nil {
		owner, pass, linked = s.link.owner()
	}
	if linked {
		signedIn = "ok"
	}
	abilities := features
	if s.hasPass() {
		abilities += ",dvr" // recording belongs to the pass
	}
	tls := s.link != nil && s.link.cert.Load() != nil
	convert := s.converts()
	return c.set("allowCameraUpload", false).set("allowChannelAccess", false).set("allowMediaDeletion", false).set("allowSharing", true).set("allowSync", false).set("allowTuners", true).
		set("apiVersion", "1.2.5").set("audiobook", false).set("backgroundProcessing", false).set("certificate", tls).set("companionProxy", false).set("countryCode", "usa").
		set("diagnostics", "").set("eventStream", true).set("friendlyName", s.name()).set("hubSearch", true).set("isDesktop", false).set("itemClusters", false).
		set("livetv", 7).set("machineIdentifier", s.machineID).set("mediaProviders", true).set("multiuser", true).set("musicAnalysis", 0).
		set("myPlex", linked).set("myPlexMappingState", "unknown").set("myPlexSigninState", signedIn).set("myPlexSubscription", pass).set("myPlexUsername", owner).
		set("offlineTranscode", 0).set("ownerFeatures", abilities).set("photoAutoTag", false).set("platform", "Linux").set("platformVersion", "6.1").set("pluginHost", false).
		set("pushNotifications", false).set("readOnlyLibraries", true).set("streamingBrainABRVersion", 0).set("streamingBrainVersion", 2).set("sync", false).
		set("transcoderActiveVideoSessions", s.converting()).set("transcoderAudio", convert).set("transcoderLyrics", false).set("transcoderPhoto", true).
		set("transcoderSubtitles", convert).set("transcoderVideo", convert).set("transcoderVideoRemuxOnly", false).
		set("transcoderVideoBitrates", "64,96,208,320,720,1500,2000,3000,4000,8000,10000,12000,20000").
		set("transcoderVideoQualities", "0,1,2,3,4,5,6,7,8,9,10,11,12").
		set("transcoderVideoResolutions", "128,128,160,240,320,480,768,720,720,1080,1080,1080,1080").
		set("updatedAt", s.started.Unix()).set("updater", false).set("version", Version).set("voiceSearch", false)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	c := s.about(container())
	for _, d := range []string{"activities", "butler", "clients", "devices", "diagnostics", "hubs", "identity", "library", "livetv", "media", "playQueues", "playlists", "player", "resources", "search", "security", "servers", "statistics", "system", "transcode", "updater", "user", "video"} {
		c.add(el("Directory").set("count", 1).set("key", d).set("title", d))
	}
	reply(w, r, c)
}

func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	content := el("Feature").set("key", "/library/sections").set("type", "content")
	content.add(el("Directory").set("hubKey", "/hubs").set("title", "Home"))
	pivot := func(id, key, kind, title, context, symbol string) *node {
		return el("Pivot").set("id", id).set("key", key).set("type", kind).set("title", title).set("context", context).set("symbol", symbol)
	}
	for _, sec := range s.sections(r) {
		full := s.sectionNode(sec)
		kind := "1"
		if sec.kind == "show" {
			kind = "2"
		}
		d := el("Directory")
		for _, a := range []string{"agent", "language", "refreshing", "scanner", "uuid"} {
			d.set(a, full.get(a))
		}
		d.set("id", text(sec.num)).set("key", sec.path()).set("hubKey", "/hubs/sections/"+text(sec.num)).set("type", sec.kind).set("title", sec.title).
			set("updatedAt", full.get("updatedAt")).set("scannedAt", full.get("scannedAt"))
		d.add(pivot("recommended", "/hubs/sections/"+text(sec.num), "hub", "Recommended", "content.discover", "star"),
			pivot("library", sec.path()+"/all?type="+kind, "list", "Library", "content.library", "library"))
		content.add(d)
	}
	content.add(el("Directory").set("id", "playlists").set("key", "/playlists").set("type", "playlist").set("title", "Playlists").
		add(pivot("playlists.video", "/playlists?playlistType=video", "list", "Video", "content.playlists.video", "playlist")))
	feature := func(kind, key string) *node { return el("Feature").opt("key", key).set("type", kind) }
	lib := el("MediaProvider").set("identifier", libraryID).set("title", "Library").set("types", "video").set("protocols", "stream").add(
		content,
		feature("search", "/hubs/search"), feature("match", "/library/matches"), feature("metadata", "/library/metadata"), feature("rate", "/:/rate"),
		feature("imagetranscoder", "/photo/:/transcode"), feature("promoted", "/hubs/promoted"), feature("continuewatching", "/hubs/continueWatching"),
		feature("actions", "/actions").add(el("Action").set("id", "removeFromContinueWatching").set("key", "/actions/removeFromContinueWatching")),
		feature("playlist", "/playlists").set("flavor", "universal"), feature("playqueue", "/playQueues").set("flavor", "universal"),
		feature("collection", "/library/collections"),
		el("Feature").set("scrobbleKey", "/:/scrobble").set("unscrobbleKey", "/:/unscrobble").set("key", "/:/timeline").set("type", "timeline"),
		feature("queryParser", ""), feature("universalsearch", "/library/search"),
	)
	c := s.about(container()).add(lib)
	if s.hasTV(r) {
		c.add(s.liveProvider())
	}
	reply(w, r, c)
}

// prefs are the server settings apps read.
func (s *Server) handlePrefs(w http.ResponseWriter, r *http.Request) {
	c := container()
	setting := func(id, label, kind, value, group string) {
		c.add(el("Setting").set("id", id).set("label", label).set("summary", "").set("type", kind).set("default", value).set("value", value).
			set("hidden", false).set("advanced", false).set("group", group))
	}
	setting("FriendlyName", "Friendly name", "text", s.name(), "general")
	setting("LibraryVideoPlayedThreshold", "Video played threshold", "int", "90", "library")
	setting("OnDeckWindow", "Weeks to consider for Continue Watching", "int", "16", "library")
	setting("allowMediaDeletion", "Allow media deletion", "bool", "false", "library")
	reply(w, r, c)
}

func empty(w http.ResponseWriter, r *http.Request) { reply(w, r, container()) }

func (s *Server) routes(r *mux.Router) {
	get := []string{http.MethodGet, http.MethodHead}
	h := func(path string, fn http.HandlerFunc, methods ...string) {
		r.HandleFunc(path, fn).Methods(methods...)
		if !strings.HasSuffix(path, "/") { // apps write some paths with a slash at the end
			r.HandleFunc(path+"/", fn).Methods(methods...)
		}
	}
	a := func(path string, fn http.HandlerFunc, methods ...string) { h(path, s.auth(fn), methods...) }

	h("/identity", s.handleIdentity, get...)
	h("/livetv/logos/{id:[0-9]+}/{version:[0-9]+}/{signature:[0-9a-f]+}", s.handleLogo, get...) // logo.go
	r.HandleFunc("/", s.auth(s.handleRoot)).Methods(get...)
	a("/media/providers", s.handleProviders, get...)
	a("/:/prefs", s.handlePrefs, get...)
	for _, p := range []string{"/servers", "/clients", "/clients/profiles", "/system/agents", "/butler", "/updater/status", "/statistics/media",
		"/statistics/bandwidth", "/devices", "/channels/all", "/player/proxy/poll", "/myplex/claim", "/diagnostics", "/system"} {
		a(p, empty, get...)
	}
	a("/updater/check", empty, http.MethodPut) // the phone app asks after signing in

	a("/library", s.handleSections, get...)
	a("/library/sections", s.handleSections, get...)
	a("/library/all", s.handleCatalogued, get...) // discover.go
	a("/library/matches", s.handleMatches, get...)
	a("/library/sections/all", s.handleSections, get...)
	a("/library/sections/{section:[0-9]+}", s.handleSection, get...)
	a("/library/sections/{section:[0-9]+}/{list:all|unwatched|newest|recentlyAdded}", s.handleAll, get...)
	a("/library/sections/{section:[0-9]+}/composite/{version}", s.handleImage, get...)
	a("/library/sections/{section:[0-9]+}/{what}", s.handleValues, get...)
	a("/library/metadata/{ids:[0-9,]+}", s.handleMetadata, get...)
	a("/library/metadata/{id:[0-9]+}/{what:children|allLeaves|grandchildren}", s.handleChildren, get...)
	a("/library/metadata/{id:[0-9]+}/{what:similar|related}", s.handleRelated, get...)
	a("/library/metadata/{id:[0-9]+}/{what:extras|collections|reviews|posters|arts}", empty, get...)
	a("/library/metadata/{id:[0-9]+}/{what:thumb|art|squareArt|clearLogo|banner|poster}/{version}", s.handleImage, get...)
	a("/library/metadata/{id:[0-9]+}/{what:thumb|art|squareArt|clearLogo|banner|poster}", s.handleImage, get...)
	put, post, del := http.MethodPut, http.MethodPost, http.MethodDelete
	a("/library/metadata/{id:[0-9]+}/{what:refresh|analyze|match|unmatch}", s.handleRefresh, put)
	a("/library/parts/{id:[0-9]+}/{changed}/{file}", s.handlePart, get...)
	a("/library/parts/{id:[0-9]+}", s.handleChoose, put, post)
	a("/library/streams/{id:[0-9]+}", s.handleStream, get...)
	a("/library/streams/{id:[0-9]+}.{ext:srt|ass|vtt}", s.handleStream, get...)
	a("/library/collections", s.handleCollections, post)
	a("/library/collections/{id:[0-9]+}", s.handleCollection, http.MethodGet, http.MethodHead, put, del)
	a("/library/collections/{id:[0-9]+}/{what:children|items}", s.handleCollectionItems, http.MethodGet, http.MethodHead, put, post)
	a("/library/collections/{id:[0-9]+}/{what:children|items}/{item:[0-9]+}", s.handleCollectionItems, del)
	a("/playlists", s.handlePlaylists, http.MethodGet, http.MethodHead, post)
	a("/playlists/all", s.handlePlaylists, http.MethodGet, http.MethodHead)
	a("/playlists/{id:[0-9]+}", s.handlePlaylist, http.MethodGet, http.MethodHead, put, del)
	a("/playlists/{id:[0-9]+}/items", s.handlePlaylistItems, http.MethodGet, http.MethodHead, put, post, del)
	a("/playlists/{id:[0-9]+}/items/{item:[0-9]+}", s.handlePlaylistItem, del)
	a("/playlists/{id:[0-9]+}/items/{item:[0-9]+}/move", s.handlePlaylistItem, put)
	a("/playQueues", s.handleNewQueue, post)
	a("/playQueues/{id:[0-9]+}", s.handleQueue, http.MethodGet, http.MethodHead, put)
	a("/playQueues/{id:[0-9]+}/items", s.handleQueue, del)
	a("/playQueues/{id:[0-9]+}/{what:shuffle|unshuffle|reset}", s.handleQueue, put)
	a("/playQueues/{id:[0-9]+}/items/{item:[0-9]+}", s.handleQueue, del)
	a("/playQueues/{id:[0-9]+}/items/{item:[0-9]+}/move", s.handleQueue, put)

	const universal = "/video/:/transcode/universal/"
	a(universal+"decision", s.handleDecision, get...)
	r.HandleFunc(universal+"start", s.again(s.handleStart)).Methods(get...)
	r.HandleFunc(universal+"start.{ext:m3u8|mpd}", s.again(s.handleStart)).Methods(get...)
	a(universal+"stop", s.handleStop, http.MethodGet, http.MethodHead, put, post, del)
	a(universal+"ping", s.handlePing, http.MethodGet, http.MethodHead, put, post)
	a(universal+"subtitles", s.handleSubtitles, get...)
	// Players load these without a token; the secret authorises them.
	r.HandleFunc(universal+"session/{session}/{secret}/{track:[01]}/{file}", s.handleDash).Methods(get...)
	r.HandleFunc(universal+"session/{session}/{secret}/{file}", s.handleSession).Methods(get...)
	a("/transcode/sessions", s.handleTranscodes, get...)
	a("/status/sessions", s.handleStatus, get...)
	a("/status/sessions/history/all", empty, get...)
	a("/:/timeline", s.handleTimeline, http.MethodGet, post, put)
	a("/security/token", s.handleSecurityToken, get...)
	a("/:/scrobble", s.handleWatched(true), http.MethodGet, post, put)
	a("/:/unscrobble", s.handleWatched(false), http.MethodGet, post, put)
	a("/:/rate", s.handleRate, http.MethodGet, post, put)
	a("/actions/removeFromContinueWatching", s.handleForget, put, post, http.MethodGet)
	a("/:/websockets/notifications", s.handleSocket, http.MethodGet)
	a("/:/eventsource/notifications", s.handleEventStream, http.MethodGet)

	a("/livetv/dvrs", s.handleDVRs, get...)
	a("/livetv/dvrs/{dvr}", s.handleDVRs, get...)
	a("/livetv/dvrs/{dvr}/reloadGuide", func(w http.ResponseWriter, _ *http.Request) { done(w) }, post)
	a("/livetv/dvrs/{dvr}/channels/{channel}/tune", s.handleTune, post)
	a("/activities", s.handleActivities, get...)
	a("/media/subscriptions", s.handleRules, http.MethodGet, http.MethodHead, post) // recordings.go
	a("/media/subscriptions/template", s.handleTemplate, get...)
	a("/media/subscriptions/scheduled", s.handleScheduled, get...)
	a("/media/subscriptions/process", s.handleProcess, post)
	a("/media/subscriptions/{id:[0-9]+}", s.handleRule, http.MethodGet, http.MethodHead, put, del)
	a("/media/providers/2/media/subscriptions/mapping/{keys:[0-9,]+}", s.handleMapping, get...) // the guide's number
	a("/livetv/sessions", s.handleLives, get...)
	a("/livetv/sessions/{id}", s.handleLives, get...)
	a("/media/grabbers/operations", s.handleGrabs, get...)
	a("/media/grabbers/operations/{id}", s.handleGrab, http.MethodGet, http.MethodHead, del)
	a("/media/grabbers/devices", s.handleTuners, get...)
	for _, p := range []string{"/media/grabbers", "/" + epgID + "/sections"} {
		a(p, empty, get...)
	}
	a("/"+epgID+"/lineups/dvr/channels", s.handleLineup, get...)
	a("/"+epgID+"/grid", s.handleGrid, get...)
	a("/"+epgID+"/metadata/{id:[0-9]+}", s.handleProgramme, get...)
	a("/"+epgID+"/hubs/discover", s.handleDiscover, get...)

	a("/library/recentlyAdded", s.handleRecentlyAdded, get...)
	a("/library/onDeck", s.handleContinue, get...)
	a("/library/search", s.handleLibrarySearch, get...)
	h("/:/resources/{file}", s.handleImage, get...)
	a("/photo/:/transcode", s.handlePhoto, get...)
	a("/service/ultrablur/colors", s.handleBlurColors, get...)

	a("/hubs", s.handleHubs, get...)
	a("/hubs/promoted", s.handleHubs, get...)
	a("/hubs/home", s.handleHubs, get...)
	a("/hubs/continueWatching", s.handleContinue, get...)
	a("/hubs/continueWatching/items", s.handleContinue, get...)
	a("/hubs/home/continueWatching", s.handleContinue, get...)
	a("/hubs/home/onDeck", s.handleContinue, get...)
	a("/hubs/home/recentlyAdded", s.handleRecentlyAdded, get...)
	a("/hubs/search", s.handleHubSearch, get...)
	a("/hubs/sections/{section:[0-9]+}", s.handleSectionHubs, get...)
	a("/hubs/sections/{section:[0-9]+}/continueWatching/items", s.handleContinue, get...)
	a("/hubs/metadata/{id:[0-9]+}/related", s.handleRelated, get...)
	a("/hubs/metadata/{id:[0-9]+}/postplay", s.handleRelated, get...)
	a("/hubs/metadata/{id:[0-9]+}", s.handleRelated, get...)
}
