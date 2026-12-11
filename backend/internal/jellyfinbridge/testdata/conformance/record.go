//go:build ignore

// Command record captures a real Jellyfin server's API responses as the
// fixtures of TestConformance (conformance_test.go). It is not part of the
// build or the tests; record.sh runs it against a throwaway server:
//
//	go run ./internal/jellyfinbridge/testdata/conformance/record.go -server http://conf-jellyfin:8096 -out <dir>
//
// It completes the startup wizard (if needed), creates the libraries and a
// regular user, sets some user state (a favourite, a resume position, a
// played episode), then sends every case below with jellyfin-web or Android
// TV style headers and writes one fixture per case to <dir>/fixtures.
// Responses are normalised: IDs, tokens and tags become placeholders, dates
// and addresses fixed values, long arrays are cut to three entries. Only the
// shape matters to the test, plus a few enum-like values.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Clients whose headers the cases use. Values follow what the apps send:
// jellyfin-web 12.4 and the Kotlin SDK of Android TV 0.20.
var clients = map[string]clientHeader{
	"web":       {Client: "Jellyfin Web", Device: "Firefox", DeviceID: "conformance-web-device", Version: "12.4.0"},
	"androidtv": {Client: "Android TV", Device: "SHIELD Android TV", DeviceID: "conformance-androidtv-device", Version: "0.20.2"},
}

type clientHeader struct{ Client, Device, DeviceID, Version string }

func (c clientHeader) authorization(token string) string {
	// The Kotlin SDK URL-encodes values; for these values that is a no-op
	// except spaces, which it encodes as %20.
	enc := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	h := fmt.Sprintf(`MediaBrowser Client="%s", Device="%s", DeviceId="%s", Version="%s"`, enc(c.Client), enc(c.Device), enc(c.DeviceID), enc(c.Version))
	if token != "" {
		h += fmt.Sprintf(`, Token="%s"`, token)
	}
	return h
}

// A case is one request. Path and body may contain placeholders ({user},
// {movie}, ...) that the recorder fills with the Jellyfin IDs and the test
// with the bridge's. BodyFile names a JSON file in requests/.
type caseDef struct {
	Name     string `json:"case"`
	Method   string `json:"method"`
	Path     string `json:"path"`
	Client   string `json:"client"`
	Auth     bool   `json:"auth"`
	Body     any    `json:"body,omitempty"`
	BodyFile string `json:"bodyFile,omitempty"`
}

const (
	webListFields = "PrimaryImageAspectRatio,MediaSourceCount"
	// Android TV's ItemRepository.itemFields (full item) and browseFields (rows).
	atvItemFields   = "CanDelete,ChannelInfo,Chapters,ChildCount,CumulativeRunTimeTicks,DateCreated,DisplayPreferencesId,Genres,ItemCounts,MediaSourceCount,MediaSources,MediaStreams,Overview,Path,PrimaryImageAspectRatio,Taglines,Trickplay"
	atvBrowseFields = "CanDelete,ChildCount,DateCreated,Genres,Overview,PrimaryImageAspectRatio"
	images          = "&ImageTypeLimit=1&EnableImageTypes=Primary,Backdrop,Banner,Thumb"
)

var cases = []caseDef{
	// Anonymous: server discovery and login screen.
	{Name: "system_info_public", Method: "GET", Path: "/System/Info/Public", Client: "web"},
	{Name: "system_info_public_androidtv", Method: "GET", Path: "/System/Info/Public", Client: "androidtv"},
	{Name: "branding_configuration", Method: "GET", Path: "/Branding/Configuration", Client: "web"},
	{Name: "quickconnect_enabled", Method: "GET", Path: "/QuickConnect/Enabled", Client: "androidtv"},
	{Name: "users_public", Method: "GET", Path: "/Users/Public", Client: "web"},
	{Name: "authenticate_web", Method: "POST", Path: "/Users/AuthenticateByName", Client: "web", Body: map[string]string{"Username": "{username}", "Pw": "{password}"}},
	{Name: "authenticate_androidtv", Method: "POST", Path: "/Users/AuthenticateByName", Client: "androidtv", Body: map[string]string{"Username": "{username}", "Pw": "{password}"}},

	// Signed in: user, server, home screen.
	{Name: "system_info", Method: "GET", Path: "/System/Info", Client: "web", Auth: true},
	{Name: "users_me", Method: "GET", Path: "/Users/Me", Client: "web", Auth: true},
	{Name: "users_by_id_androidtv", Method: "GET", Path: "/Users/{user}", Client: "androidtv", Auth: true},
	{Name: "userviews", Method: "GET", Path: "/UserViews?userId={user}", Client: "web", Auth: true},
	{Name: "userviews_androidtv", Method: "GET", Path: "/UserViews?userId={user}&includeHidden=false", Client: "androidtv", Auth: true},
	{Name: "displaypreferences_usersettings", Method: "GET", Path: "/DisplayPreferences/usersettings?userId={user}&client=emby", Client: "web", Auth: true},
	{Name: "useritems_resume", Method: "GET", Path: "/UserItems/Resume?userId={user}&Limit=12&Recursive=true&Fields=PrimaryImageAspectRatio" + images + "&EnableTotalRecordCount=false&MediaTypes=Video", Client: "web", Auth: true},
	{Name: "useritems_resume_androidtv", Method: "GET", Path: "/UserItems/Resume?userId={user}&limit=50&fields=" + atvBrowseFields + "&imageTypeLimit=1&enableTotalRecordCount=false&mediaTypes=Video&excludeItemTypes=AudioBook", Client: "androidtv", Auth: true},
	{Name: "shows_nextup", Method: "GET", Path: "/Shows/NextUp?userId={user}&Limit=24&Fields=PrimaryImageAspectRatio,DateCreated,Path,MediaSourceCount" + images + "&EnableTotalRecordCount=false&DisableFirstEpisode=false&EnableResumable=false&EnableRewatching=false", Client: "web", Auth: true},
	{Name: "shows_nextup_androidtv", Method: "GET", Path: "/Shows/NextUp?userId={user}&limit=50&fields=" + atvBrowseFields + "&imageTypeLimit=1&enableTotalRecordCount=false", Client: "androidtv", Auth: true},
	{Name: "items_latest_movies", Method: "GET", Path: "/Items/Latest?userId={user}&Limit=16&Fields=PrimaryImageAspectRatio,Path" + images + "&ParentId={moviesView}", Client: "web", Auth: true},
	{Name: "items_latest_shows_androidtv", Method: "GET", Path: "/Items/Latest?userId={user}&parentId={showsView}&fields=" + atvBrowseFields + "&imageTypeLimit=1&groupItems=true&limit=50", Client: "androidtv", Auth: true},

	// Libraries.
	{Name: "items_movies", Method: "GET", Path: "/Items?userId={user}&SortBy=SortName,ProductionYear&SortOrder=Ascending&IncludeItemTypes=Movie&Recursive=true&Fields=" + webListFields + images + "&StartIndex=0&ParentId={moviesView}&Limit=100", Client: "web", Auth: true},
	{Name: "items_series_androidtv", Method: "GET", Path: "/Items?userId={user}&parentId={showsView}&includeItemTypes=Series&recursive=true&sortBy=SortName&sortOrder=Ascending&fields=" + atvItemFields + "&imageTypeLimit=1&startIndex=0&limit=50&enableTotalRecordCount=true", Client: "androidtv", Auth: true},
	{Name: "items_search", Method: "GET", Path: "/Items?userId={user}&searchTerm=conformance&Limit=24&Fields=PrimaryImageAspectRatio,CanDelete,MediaSourceCount&Recursive=true&EnableTotalRecordCount=false&ImageTypeLimit=1&IncludePeople=false&IncludeMedia=true&IncludeGenres=false&IncludeStudios=false&IncludeArtists=false&IncludeItemTypes=Movie,Series", Client: "web", Auth: true},
	{Name: "items_filters", Method: "GET", Path: "/Items/Filters?UserId={user}&ParentId={moviesView}&IncludeItemTypes=Movie", Client: "web", Auth: true},
	{Name: "items_filters2", Method: "GET", Path: "/Items/Filters2?UserId={user}&ParentId={moviesView}&IncludeItemTypes=Movie", Client: "web", Auth: true},
	{Name: "genres", Method: "GET", Path: "/Genres?userId={user}&SortBy=SortName&SortOrder=Ascending&IncludeItemTypes=Movie&Recursive=true&Fields=PrimaryImageAspectRatio,ItemCounts&StartIndex=0&ParentId={moviesView}", Client: "web", Auth: true},
	{Name: "persons", Method: "GET", Path: "/Persons?userId={user}&searchTerm=Alice&Limit=24&Fields=PrimaryImageAspectRatio&EnableTotalRecordCount=false&ImageTypeLimit=1", Client: "web", Auth: true},
	{Name: "search_hints", Method: "GET", Path: "/Search/Hints?userId={user}&searchTerm=conformance&limit=10", Client: "androidtv", Auth: true},

	// Details.
	{Name: "item_movie", Method: "GET", Path: "/Items/{movie}?userId={user}", Client: "web", Auth: true},
	{Name: "item_movie_androidtv", Method: "GET", Path: "/Items/{movie}?userId={user}", Client: "androidtv", Auth: true},
	{Name: "item_series", Method: "GET", Path: "/Items/{series}?userId={user}", Client: "web", Auth: true},
	{Name: "item_season", Method: "GET", Path: "/Items/{season}?userId={user}", Client: "androidtv", Auth: true},
	{Name: "item_episode", Method: "GET", Path: "/Items/{episode2}?userId={user}", Client: "androidtv", Auth: true},
	{Name: "shows_seasons", Method: "GET", Path: "/Shows/{series}/Seasons?userId={user}&Fields=ItemCounts,PrimaryImageAspectRatio,CanDelete,MediaSourceCount", Client: "web", Auth: true},
	{Name: "shows_episodes", Method: "GET", Path: "/Shows/{series}/Episodes?userId={user}&seasonId={season}&Fields=ItemCounts,PrimaryImageAspectRatio,CanDelete,MediaSourceCount,Overview", Client: "web", Auth: true},
	{Name: "shows_episodes_androidtv", Method: "GET", Path: "/Shows/{series}/Episodes?userId={user}&seasonId={season}&fields=" + atvItemFields, Client: "androidtv", Auth: true},

	// Playback.
	{Name: "playbackinfo_web", Method: "POST", Path: "/Items/{movie}/PlaybackInfo?UserId={user}&StartTimeTicks=0&IsPlayback=true&AutoOpenLiveStream=true&MaxStreamingBitrate=140000000", Client: "web", Auth: true, BodyFile: "playbackinfo_web.json"},
	{Name: "playbackinfo_androidtv", Method: "POST", Path: "/Items/{movie}/PlaybackInfo", Client: "androidtv", Auth: true, BodyFile: "playbackinfo_androidtv.json"},

	// Misc.
	{Name: "sessions", Method: "GET", Path: "/Sessions?ActiveWithinSeconds=960", Client: "web", Auth: true},
	{Name: "localization_cultures", Method: "GET", Path: "/Localization/Cultures", Client: "web", Auth: true},
	{Name: "livetv_info", Method: "GET", Path: "/LiveTv/Info", Client: "androidtv", Auth: true},
}

type fixture struct {
	caseDef
	// Schema is the OpenAPI response type ("BaseItemDto", "[]BaseItemDto"),
	// see openapi.json.
	Schema   string `json:"schema,omitempty"`
	Status   int    `json:"status"`
	Response any    `json:"response,omitempty"`
}

type recorder struct {
	server   string
	out      string
	http     *http.Client
	ids      map[string]string // placeholder -> Jellyfin value
	username string
	password string
	tokens   map[string]string // client -> user token
	norm     *normaliser
	api      *openAPI
}

func main() {
	server := flag.String("server", "http://localhost:8096", "Jellyfin base URL")
	out := flag.String("out", ".", "conformance directory (fixtures/ is rewritten, requests/ is read)")
	flag.Parse()
	adminPassword := os.Getenv("CONF_ADMIN_PASSWORD")
	if adminPassword == "" {
		log.Fatal("CONF_ADMIN_PASSWORD is not set (record.sh sets a random one)")
	}
	r := &recorder{
		server: strings.TrimRight(*server, "/"), out: *out,
		http:     &http.Client{Timeout: 60 * time.Second},
		ids:      map[string]string{},
		username: "conf-user",
		password: randomHex(12),
		tokens:   map[string]string{},
	}
	r.waitReady()
	admin := r.setup(adminPassword)
	r.prepareUser(admin)
	r.waitForLibrary(admin)
	r.discover()
	r.setUserState()
	r.norm = newNormaliser(r.ids)
	r.api = r.fetchOpenAPI()
	r.recordAll()
	r.recordSocket()
	r.api.writeSubset(filepath.Join(r.out, "openapi.json"))
	log.Printf("wrote %d fixtures to %s", len(cases)+2, filepath.Join(r.out, "fixtures"))
}

// --- server setup ---------------------------------------------------------

func (r *recorder) waitReady() {
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		status, body, err := r.send("GET", "/System/Info/Public", "web", "", nil)
		if err == nil && status == 200 && bytes.Contains(body, []byte(`"Version"`)) {
			return
		}
		time.Sleep(2 * time.Second)
	}
	log.Fatal("server did not come up")
}

// setup completes the startup wizard on a fresh server and returns an admin token.
func (r *recorder) setup(adminPassword string) string {
	var info struct{ StartupWizardCompleted bool }
	r.mustJSON("GET", "/System/Info/Public", "web", "", nil, &info)
	if !info.StartupWizardCompleted {
		r.must("POST", "/Startup/Configuration", "web", "", map[string]string{"ServerName": "conformance", "UICulture": "en-US", "MetadataCountryCode": "US", "PreferredMetadataLanguage": "en"})
		r.must("GET", "/Startup/User", "web", "", nil)
		r.must("POST", "/Startup/User", "web", "", map[string]string{"Name": "conf-admin", "Password": adminPassword})
		r.must("POST", "/Startup/RemoteAccess", "web", "", map[string]bool{"EnableRemoteAccess": true})
		r.must("POST", "/Startup/Complete", "web", "", nil)
	}
	var auth struct{ AccessToken string }
	r.mustJSON("POST", "/Users/AuthenticateByName", "web", "", map[string]string{"Username": "conf-admin", "Pw": adminPassword}, &auth)
	admin := auth.AccessToken

	var folders []struct{ Name string }
	r.mustJSON("GET", "/Library/VirtualFolders", "web", admin, nil, &folders)
	have := map[string]bool{}
	for _, f := range folders {
		have[f.Name] = true
	}
	for _, lib := range []struct{ name, kind, path string }{{"Movies", "movies", "/media/movies"}, {"Shows", "tvshows", "/media/shows"}} {
		if have[lib.name] {
			continue
		}
		q := url.Values{"name": {lib.name}, "collectionType": {lib.kind}, "paths": {lib.path}, "refreshLibrary": {"false"}}
		r.must("POST", "/Library/VirtualFolders?"+q.Encode(), "web", admin, map[string]any{"LibraryOptions": map[string]any{
			"EnableRealtimeMonitor": false, "EnableChapterImageExtraction": false, "ExtractChapterImagesDuringLibraryScan": false,
			"EnableTrickplayImageExtraction": false, "PathInfos": []map[string]string{{"Path": lib.path}},
		}})
	}
	r.must("POST", "/Library/Refresh", "web", admin, nil)
	return admin
}

// prepareUser (re)creates the regular user the cases sign in as, with a fresh
// random password, visible on the login screen (for /Users/Public).
func (r *recorder) prepareUser(admin string) {
	var users []struct{ Name, Id string }
	r.mustJSON("GET", "/Users", "web", admin, nil, &users)
	for _, u := range users {
		if u.Name == r.username {
			r.must("DELETE", "/Users/"+u.Id, "web", admin, nil)
		}
	}
	var created struct {
		Id     string
		Policy map[string]any
	}
	r.mustJSON("POST", "/Users/New", "web", admin, map[string]string{"Name": r.username, "Password": r.password}, &created)
	created.Policy["IsHidden"] = false
	r.must("POST", "/Users/"+created.Id+"/Policy", "web", admin, created.Policy)
	r.ids["user"] = created.Id
}

// waitForLibrary waits for the scan, and for the season to get the dates
// Jellyfin derives from its episodes, which a fresh scan may leave out: a
// further refresh fills them in.
func (r *recorder) waitForLibrary(admin string) {
	deadline := time.Now().Add(5 * time.Minute)
	nextRefresh := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var res struct {
			Items []struct {
				Type           string
				ProductionYear *int
			}
		}
		r.mustJSON("GET", "/Items?Recursive=true&IncludeItemTypes=Movie,Series,Season,Episode", "web", admin, nil, &res)
		counts := map[string]int{}
		seasonDated := false
		for _, it := range res.Items {
			counts[it.Type]++
			seasonDated = seasonDated || (it.Type == "Season" && it.ProductionYear != nil)
		}
		var tasks []struct{ Key, State string }
		r.mustJSON("GET", "/ScheduledTasks?isHidden=false", "web", admin, nil, &tasks)
		busy := false
		for _, t := range tasks {
			busy = busy || (t.Key == "RefreshLibrary" && t.State != "Idle")
		}
		scanned := counts["Movie"] == 1 && counts["Series"] == 1 && counts["Season"] == 1 && counts["Episode"] == 2 && !busy
		if scanned && seasonDated {
			return
		}
		if scanned && time.Now().After(nextRefresh) {
			r.must("POST", "/Library/Refresh", "web", admin, nil)
			nextRefresh = time.Now().Add(20 * time.Second)
		}
		time.Sleep(2 * time.Second)
	}
	log.Fatal("library scan did not finish")
}

// discover signs the user in on both clients and finds the IDs the
// placeholders stand for.
func (r *recorder) discover() {
	for client := range clients {
		var auth struct{ AccessToken string }
		r.mustJSON("POST", "/Users/AuthenticateByName", client, "", map[string]string{"Username": r.username, "Pw": r.password}, &auth)
		r.tokens[client] = auth.AccessToken
		r.ids["token-"+client] = auth.AccessToken
	}
	tok := r.tokens["web"]
	var info struct{ Id string }
	r.mustJSON("GET", "/System/Info/Public", "web", "", nil, &info)
	r.ids["server"] = info.Id

	type item struct{ Id, Name, Type, CollectionType string }
	var views struct{ Items []item }
	r.mustJSON("GET", "/UserViews?userId="+r.ids["user"], "web", tok, nil, &views)
	for _, v := range views.Items {
		switch v.CollectionType {
		case "movies":
			r.ids["moviesView"] = v.Id
		case "tvshows":
			r.ids["showsView"] = v.Id
		}
	}
	var all struct{ Items []item }
	r.mustJSON("GET", "/Items?userId="+r.ids["user"]+"&Recursive=true&IncludeItemTypes=Movie,Series,Season,Episode&SortBy=SortName", "web", tok, nil, &all)
	for _, it := range all.Items {
		switch {
		case it.Type == "Movie":
			r.ids["movie"] = it.Id
		case it.Type == "Series":
			r.ids["series"] = it.Id
		case it.Type == "Season":
			r.ids["season"] = it.Id
		case it.Type == "Episode" && it.Name == "Episode 1":
			r.ids["episode1"] = it.Id
		case it.Type == "Episode" && it.Name == "Episode 2":
			r.ids["episode2"] = it.Id
		}
	}
	var persons struct{ Items []item }
	r.mustJSON("GET", "/Persons?userId="+r.ids["user"]+"&searchTerm=Alice", "web", tok, nil, &persons)
	if len(persons.Items) > 0 {
		r.ids["person"] = persons.Items[0].Id
	}
	for _, k := range []string{"user", "server", "moviesView", "showsView", "movie", "series", "season", "episode1", "episode2", "person"} {
		if r.ids[k] == "" {
			log.Fatalf("could not find %s", k)
		}
	}
}

// setUserState gives the shapes that depend on user data something to show:
// a favourite movie with a resume position (Resume) and a played first
// episode (Next Up: episode 2).
func (r *recorder) setUserState() {
	tok, user := r.tokens["web"], r.ids["user"]
	r.must("POST", "/UserFavoriteItems/"+r.ids["movie"]+"?userId="+user, "web", tok, nil)
	r.must("POST", "/UserItems/"+r.ids["movie"]+"/UserData?userId="+user, "web", tok, map[string]any{"PlaybackPositionTicks": 30_000_000})
	r.must("POST", "/UserPlayedItems/"+r.ids["episode1"]+"?userId="+user, "web", tok, nil)
}

// --- recording ------------------------------------------------------------

func (r *recorder) recordAll() {
	dir := filepath.Join(r.out, "fixtures")
	if err := os.RemoveAll(dir); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal(err)
	}
	for _, c := range cases {
		var body any = c.Body
		if c.BodyFile != "" {
			raw, err := os.ReadFile(filepath.Join(r.out, "requests", c.BodyFile))
			if err != nil {
				log.Fatal(err)
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				log.Fatalf("%s: %v", c.BodyFile, err)
			}
		}
		body = r.fillAny(body)
		token := ""
		if c.Auth {
			token = r.tokens[c.Client]
		}
		status, raw, err := r.send(c.Method, r.fill(c.Path), c.Client, token, body)
		if err != nil {
			log.Fatalf("%s: %v", c.Name, err)
		}
		f := fixture{caseDef: c, Status: status, Schema: r.api.responseSchema(c.Method, c.Path)}
		if c.Path == "/Users/AuthenticateByName" && status == 200 {
			// A new sign-in from the same device ends the previous session.
			var auth struct{ AccessToken string }
			if err := json.Unmarshal(raw, &auth); err != nil || auth.AccessToken == "" {
				log.Fatalf("%s: no token: %v", c.Name, err)
			}
			r.tokens[c.Client] = auth.AccessToken
			r.norm.known[canonicalID(auth.AccessToken)] = "<token-" + c.Client + ">"
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			var v any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&v); err != nil {
				log.Fatalf("%s: status %d, not JSON: %.200s", c.Name, status, raw)
			}
			f.Response = r.norm.value("", v)
		}
		if status != 200 {
			log.Printf("note: %s answered %d", c.Name, status)
		}
		writeFixture(filepath.Join(dir, c.Name+".json"), f)
	}
}

// recordSocket opens /socket like jellyfin-web, records the server's first
// message (ForceKeepAlive) and its answer to a KeepAlive.
func (r *recorder) recordSocket() {
	u, _ := url.Parse(r.server)
	conn, err := net.DialTimeout("tcp", u.Host, 10*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	path := "/socket?ApiKey=" + url.QueryEscape(r.tokens["web"]) + "&deviceId=" + url.QueryEscape(clients["web"].DeviceID)
	key := base64.StdEncoding.EncodeToString(randomBytes(16))
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n", path, u.Host, key)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		log.Fatalf("socket handshake: %v %v", err, resp)
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if resp.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		log.Fatal("socket accept key mismatch")
	}
	readText := func() any {
		for {
			op, payload, err := readFrame(br)
			if err != nil {
				log.Fatalf("socket read: %v", err)
			}
			if op != 0x1 {
				continue
			}
			var v any
			dec := json.NewDecoder(bytes.NewReader(payload))
			dec.UseNumber()
			if err := dec.Decode(&v); err != nil {
				log.Fatalf("socket message: %v", err)
			}
			return v
		}
	}
	dir := filepath.Join(r.out, "fixtures")
	first := readText()
	writeFixture(filepath.Join(dir, "socket_forcekeepalive.json"), fixture{caseDef: caseDef{Name: "socket_forcekeepalive", Method: "WEBSOCKET", Path: "/socket", Client: "web", Auth: true}, Schema: r.api.root("ForceKeepAliveMessage"), Status: 101, Response: r.norm.value("", first)})
	if err := writeMaskedText(conn, []byte(`{"MessageType":"KeepAlive"}`)); err != nil {
		log.Fatal(err)
	}
	reply := readText()
	writeFixture(filepath.Join(dir, "socket_keepalive.json"), fixture{caseDef: caseDef{Name: "socket_keepalive", Method: "WEBSOCKET", Path: "/socket", Client: "web", Auth: true, Body: map[string]string{"MessageType": "KeepAlive"}}, Schema: r.api.root("OutboundKeepAliveMessage"), Status: 101, Response: r.norm.value("", reply)})
}

func readFrame(br *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := uint64(hdr[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if hdr[1]&0x80 != 0 {
		return 0, nil, errors.New("masked server frame")
	}
	payload := make([]byte, n)
	_, err := io.ReadFull(br, payload)
	return hdr[0] & 0x0f, payload, err
}

func writeMaskedText(w io.Writer, payload []byte) error {
	if len(payload) > 125 {
		return errors.New("payload too long")
	}
	mask := randomBytes(4)
	frame := []byte{0x81, 0x80 | byte(len(payload))}
	frame = append(frame, mask...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	_, err := w.Write(frame)
	return err
}

func writeFixture(path string, f any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(f); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		log.Fatal(err)
	}
}

// --- HTTP -------------------------------------------------------------------

func (r *recorder) send(method, path, client, token string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, r.server+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", clients[client].authorization(token))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func (r *recorder) must(method, path, client, token string, body any) []byte {
	status, raw, err := r.send(method, path, client, token, body)
	if err != nil || status >= 300 {
		log.Fatalf("%s %s: %d %v %.300s", method, path, status, err, raw)
	}
	return raw
}

func (r *recorder) mustJSON(method, path, client, token string, body, out any) {
	raw := r.must(method, path, client, token, body)
	if err := json.Unmarshal(raw, out); err != nil {
		log.Fatalf("%s %s: %v", method, path, err)
	}
}

// fill replaces placeholders with the Jellyfin values.
func (r *recorder) fill(s string) string {
	s = strings.ReplaceAll(s, "{username}", r.username)
	s = strings.ReplaceAll(s, "{password}", r.password)
	for k, v := range r.ids {
		s = strings.ReplaceAll(s, "{"+k+"}", v)
	}
	return s
}

func (r *recorder) fillAny(v any) any {
	switch t := v.(type) {
	case string:
		return r.fill(t)
	case map[string]any:
		out := map[string]any{}
		for k, x := range t {
			out[k] = r.fillAny(x)
		}
		return out
	case map[string]string:
		out := map[string]string{}
		for k, x := range t {
			out[k] = r.fill(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = r.fillAny(x)
		}
		return out
	}
	return v
}

// --- normalisation ----------------------------------------------------------

var (
	guidRe = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b|\b[0-9a-f]{32}\b`)
	dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})?$`)
	ipRe   = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`)
)

// Arrays longer than this are cut to three entries: the test compares
// shapes, not counts.
const maxArray = 8

type normaliser struct {
	known map[string]string // canonical id -> placeholder
	next  int
}

func newNormaliser(ids map[string]string) *normaliser {
	n := &normaliser{known: map[string]string{}}
	keys := make([]string, 0, len(ids))
	for k := range ids {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n.known[canonicalID(ids[k])] = "<" + k + ">"
	}
	return n
}

func canonicalID(s string) string { return strings.ToLower(strings.ReplaceAll(s, "-", "")) }

func (n *normaliser) value(key string, v any) any {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		// Placeholders are numbered in visiting order, so visit in an order
		// that does not depend on this server's IDs: names first, then keys
		// that are IDs or tags (ImageBlurHashes, Trickplay) by their value.
		sort.Slice(keys, func(i, j int) bool {
			idI, idJ := guidRe.MatchString(keys[i]), guidRe.MatchString(keys[j])
			if idI != idJ {
				return idJ
			}
			if idI {
				vi, _ := json.Marshal(t[keys[i]])
				vj, _ := json.Marshal(t[keys[j]])
				if c := bytes.Compare(vi, vj); c != 0 {
					return c < 0
				}
			}
			return keys[i] < keys[j]
		})
		out := make(map[string]any, len(t))
		for _, k := range keys {
			// Map keys can be IDs or tags too (ImageBlurHashes, Trickplay).
			out[n.str("", k)] = n.value(k, t[k])
		}
		return out
	case []any:
		if len(t) > maxArray {
			t = t[:3]
		}
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = n.value(key, x)
		}
		return out
	case string:
		return n.str(key, t)
	}
	return v
}

func (n *normaliser) str(key, s string) string {
	if dateRe.MatchString(s) {
		return "2000-01-01T00:00:00.0000000Z"
	}
	s = guidRe.ReplaceAllStringFunc(s, func(id string) string {
		c := canonicalID(id)
		if p, ok := n.known[c]; ok {
			return p
		}
		n.next++
		p := fmt.Sprintf("<id-%d>", n.next)
		n.known[c] = p
		return p
	})
	switch key {
	case "LocalAddress", "RemoteEndPoint", "LocalAddresses", "RemoteAddresses":
		s = ipRe.ReplaceAllString(s, "192.0.2.10")
	}
	if strings.Contains(s, "://") {
		s = ipRe.ReplaceAllString(s, "192.0.2.10")
	}
	return s
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		log.Fatal(err)
	}
	return b
}

func randomHex(n int) string { return hex.EncodeToString(randomBytes(n)) }

// --- OpenAPI subset ---------------------------------------------------------

// openAPI keeps what the test needs from the server's OpenAPI document: for
// every schema reachable from the recorded responses, its non-nullable
// properties and the types of its object, array, map and enum properties,
// plus the values of those enums. The Kotlin SDK (Android TV) is generated
// from this document: a non-nullable property without a documented default
// is a constructor parameter without a default, so a response lacking it
// fails to decode, and so does an enum value it does not know.
type openAPI struct {
	version string
	paths   map[string]any
	schemas map[string]any
	roots   map[string]bool
}

type schemaSubset struct {
	// Required lists the non-nullable properties without a default value.
	Required []string `json:"required"`
	// Props gives the type of properties that are objects ("MediaStream"),
	// arrays ("[]MediaStream"), maps ("{}TrickplayInfoDto") or enums
	// ("enum:BaseItemKind"); other properties are omitted.
	Props map[string]string `json:"props,omitempty"`
}

type apiSubset struct {
	Source  string                  `json:"source"`
	Schemas map[string]schemaSubset `json:"schemas"`
	Enums   map[string][]string     `json:"enums"`
}

func (r *recorder) fetchOpenAPI() *openAPI {
	var doc struct {
		Info       struct{ Version string }
		Paths      map[string]any
		Components struct{ Schemas map[string]any }
	}
	r.mustJSON("GET", "/api-docs/openapi.json", "web", "", nil, &doc)
	return &openAPI{version: doc.Info.Version, paths: doc.Paths, schemas: doc.Components.Schemas, roots: map[string]bool{}}
}

// responseSchema finds the documented 200 response type of a case.
func (a *openAPI) responseSchema(method, path string) string {
	path, _, _ = strings.Cut(path, "?")
	want := strings.Split(strings.Trim(path, "/"), "/")
	best, bestScore := "", -1
	for p := range a.paths {
		segs := strings.Split(strings.Trim(p, "/"), "/")
		if len(segs) != len(want) {
			continue
		}
		score := 0
		for i, s := range segs {
			param := strings.HasPrefix(s, "{")
			switch {
			case strings.EqualFold(s, want[i]):
				score++
			case param:
			default:
				score = -1
			}
			if score < 0 {
				break
			}
		}
		if score > bestScore {
			best, bestScore = p, score
		}
	}
	op, _ := dig(a.paths, best, strings.ToLower(method)).(map[string]any)
	schema, _ := dig(op, "responses", "200", "content", "application/json", "schema").(map[string]any)
	if schema == nil {
		return ""
	}
	return a.root(a.kind(schema))
}

func (a *openAPI) root(kind string) string {
	if kind != "" {
		a.roots[kind] = true
	}
	return kind
}

func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func (a *openAPI) kind(p map[string]any) string {
	if ref, ok := p["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/components/schemas/")
		s, _ := a.schemas[name].(map[string]any)
		if _, ok := s["enum"]; ok {
			return "enum:" + name
		}
		if s != nil && s["properties"] != nil {
			return name
		}
		return ""
	}
	if all, ok := p["allOf"].([]any); ok && len(all) == 1 {
		if m, ok := all[0].(map[string]any); ok {
			return a.kind(m)
		}
	}
	switch p["type"] {
	case "array":
		if items, ok := p["items"].(map[string]any); ok {
			if k := a.kind(items); k != "" {
				return "[]" + k
			}
		}
	case "object":
		if add, ok := p["additionalProperties"].(map[string]any); ok {
			if k := a.kind(add); k != "" {
				return "{}" + k
			}
		}
	}
	return ""
}

// writeSubset writes the schemas reachable from the recorded responses.
func (a *openAPI) writeSubset(path string) {
	out := apiSubset{
		Source:  "Jellyfin " + a.version + " /api-docs/openapi.json, reduced by record.go",
		Schemas: map[string]schemaSubset{},
		Enums:   map[string][]string{},
	}
	var queue []string
	for k := range a.roots {
		queue = append(queue, k)
	}
	for len(queue) > 0 {
		k := strings.TrimLeft(queue[0], "[]{}")
		queue = queue[1:]
		if name, ok := strings.CutPrefix(k, "enum:"); ok {
			if _, done := out.Enums[name]; done {
				continue
			}
			var values []string
			for _, v := range dig(a.schemas, name, "enum").([]any) {
				values = append(values, fmt.Sprint(v))
			}
			out.Enums[name] = values
			continue
		}
		if _, done := out.Schemas[k]; done {
			continue
		}
		props, _ := dig(a.schemas, k, "properties").(map[string]any)
		sub := schemaSubset{Required: []string{}, Props: map[string]string{}}
		for name, raw := range props {
			p, _ := raw.(map[string]any)
			_, hasDefault := p["default"]
			if nullable, _ := p["nullable"].(bool); !nullable && !hasDefault {
				sub.Required = append(sub.Required, name)
			}
			if kind := a.kind(p); kind != "" {
				sub.Props[name] = kind
				queue = append(queue, kind)
			}
		}
		sort.Strings(sub.Required)
		out.Schemas[k] = sub
	}
	writeFixture(path, out)
}
