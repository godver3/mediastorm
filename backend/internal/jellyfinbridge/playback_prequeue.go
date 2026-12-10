package jellyfinbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"novastream/internal/jellyfinbridge/dto"
	"novastream/internal/mediaidentity"
	"novastream/models"
	"novastream/services/playback"
)

// startPrequeue asks mediastorm to search for and resolve a stream.
// presetID ("" for the profile's own) ranks the search with a quality preset
// picked as version.
func (s *Server) startPrequeue(ctx context.Context, p *principal, ref itemRef, presetID string) (string, error) {
	req, err := s.prequeueRequest(ctx, p, ref)
	if err != nil {
		return "", err
	}
	req.QualityPreset = presetID
	body, _ := json.Marshal(req)
	var resp playback.PrequeueResponse
	if _, err := callJSON(s.deps.Handlers.Prequeue, internalRequest(ctx, p, http.MethodPost, "/api/playback/prequeue", body, nil), &resp); err != nil {
		return "", err
	}
	if resp.PrequeueID == "" {
		return "", fmt.Errorf("prequeue returned no id")
	}
	if presetID != "" {
		// mediastorm now remembers the preset for the title on this device.
		s.forgetAutoRankingAfterPick(deviceKey(p), ref)
	}
	return resp.PrequeueID, nil
}

// prequeueRequest describes an item the way mediastorm searches for it.
// absoluteEpisodeNumber is an episode's absolute (release) number from the
// series' metadata; 0 when unknown or a special.
func (s *Server) absoluteEpisodeNumber(ctx context.Context, series titleInfo, ordering string, season, episode int) int {
	if season <= 0 || episode <= 0 {
		return 0
	}
	details, err := s.seriesDetails(ctx, series, ordering)
	if err != nil || details == nil {
		return 0
	}
	for _, sn := range details.Seasons {
		if sn.Number != season {
			continue
		}
		for _, ep := range sn.Episodes {
			if ep.EpisodeNumber == episode {
				return models.ReleaseAbsoluteEpisodeNumber(details.Seasons, ep)
			}
		}
	}
	return 0
}

func (s *Server) prequeueRequest(ctx context.Context, p *principal, ref itemRef) (playback.PrequeueRequest, error) {
	req := playback.PrequeueRequest{
		UserID:  p.Profile.ID,
		Reason:  "details",
		SkipHLS: true,
	}
	// Identity comes from the canonical source ID plus the metadata service,
	// never from shared ref context, which can carry values another account
	// supplied through its watchlist.
	switch ref.Kind {
	case refMovie:
		t := s.trustedTitle(ctx, "movie", ref.Source, titleFromRef(ref))
		req.TitleID, req.TitleName, req.MediaType, req.Year = t.ID, t.Name, "movie", t.Year
		req.ImdbID, req.TmdbID, req.TvdbID = t.ExternalIDs["imdb"], t.ExternalIDs["tmdb"], t.ExternalIDs["tvdb"]
	case refEpisode:
		seriesSource := ""
		if id, _, _, ok := mediaidentity.ParseEpisodeID(ref.Source); ok {
			seriesSource = id
		}
		series := s.trustedTitle(ctx, "series", seriesSource, seriesInfoFromSeasonRef(ref))
		req.TitleID, req.TitleName, req.MediaType, req.Year = series.ID, series.Name, "series", series.Year
		req.ImdbID, req.TmdbID, req.TvdbID = series.ExternalIDs["imdb"], series.ExternalIDs["tmdb"], series.ExternalIDs["tvdb"]
		req.SeasonNumber, req.EpisodeNumber = ref.Ctx.Season, ref.Ctx.Episode
		if seasonOrdering(ref.Ctx.SeasonOrdering) != "" {
			// Numbered in another ordering than library files are named
			// in (aired): no library copy for it.
			req.NoLibraryCopy = true
		} else {
			// Its absolute number, as the other clients send it: a library
			// of files named by it (anime) has the episode under that number.
			req.AbsoluteEpisodeNumber = s.absoluteEpisodeNumber(ctx, series, "", ref.Ctx.Season, ref.Ctx.Episode)
		}
	default:
		return req, fmt.Errorf("item kind %s is not playable", ref.Kind)
	}
	// The canonical form mediastorm keys titles by (the prequeue converts
	// to it too): a series known here by its TVDB ID is tmdb:tv:N there, so
	// the preset remembered for it, the search and the playback all match.
	if canonical := mediaidentity.CanonicalTitleID(req.MediaType, req.TitleID, map[string]string{
		"imdb": req.ImdbID, "tmdb": req.TmdbID, "tvdb": req.TvdbID,
	}); canonical != "" {
		req.TitleID = canonical
	}
	if strings.TrimSpace(req.TitleID) == "" || strings.TrimSpace(req.TitleName) == "" {
		return req, fmt.Errorf("missing title identity")
	}
	return req, nil
}

// prewarm starts resolving a stream in the background (the next episode
// while one plays), so pressing play is fast.
func (s *Server) prewarm(p *principal, itemID string) {
	ref, ok := s.ids.get(itemID)
	if !ok || (ref.Kind != refMovie && ref.Kind != refEpisode) || s.deps.Handlers.Prequeue == nil {
		return
	}
	if _, exists := s.plays.latestForItem(p.Profile.ID, itemID, p.Client.DeviceID, ""); exists {
		return
	}
	if caps := s.autoCaps(p, itemID, nil); caps != nil {
		// The device's caps are known from its last playback: pick the
		// release for it now.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), autoPrequeueWait+autoPickBudget)
			defer cancel()
			s.pickAuto(ctx, p, itemID, ref, caps, "")
		}()
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		prequeueID, err := s.startPrequeue(ctx, p, ref, "")
		if err != nil {
			log.Printf("[jellyfin-bridge] prewarm %s: %v", ref.Source, err)
			return
		}
		s.probePrequeued(p, itemID, prequeueID)
	}()
}

// playAutoPick fills an automatic play session from pickAuto.
func (s *Server) playAutoPick(p *principal, sess *playSession, caps *hlsClientCaps) {
	ctx, cancel := context.WithTimeout(context.Background(), autoPrequeueWait+autoPickBudget+5*time.Second)
	defer cancel()
	status, probe := s.pickAuto(ctx, p, sess.ItemID, sess.Ref, caps, sess.PresetID)
	if status == nil {
		status = &playback.PrequeueStatusResponse{Status: playback.PrequeueStatusFailed, Error: "no stream found in time"}
	}
	published := *status // every session gets its own copy
	sess.mu.Lock()
	sess.status = &published
	if probe != nil && probe.path == published.StreamPath {
		sess.probe = probe
	}
	if published.Duration > 0 {
		sess.duration = published.Duration
	}
	sess.mu.Unlock()
}

// awaitPrequeue polls the prequeue until it is ready, failed, or wait expires.
func (s *Server) awaitPrequeue(ctx context.Context, p *principal, sess *playSession, wait time.Duration) *playback.PrequeueStatusResponse {
	deadline := time.Now().Add(wait)
	for {
		sess.mu.Lock()
		cached := sess.status
		prequeueID := sess.prequeueID
		sess.mu.Unlock()
		if cached != nil && (cached.Status == playback.PrequeueStatusReady || cached.Status == playback.PrequeueStatusFailed) {
			return cached
		}
		if prequeueID == "" {
			// A picked release resolves in its own goroutine.
			if time.Now().After(deadline) {
				return cached
			}
			select {
			case <-ctx.Done():
				return cached
			case <-time.After(300 * time.Millisecond):
			}
			continue
		}
		var status playback.PrequeueStatusResponse
		req := internalRequest(ctx, p, http.MethodGet, "/api/playback/prequeue/"+prequeueID, nil, map[string]string{"prequeueID": prequeueID})
		if code, err := callJSON(s.deps.Handlers.PrequeueStatus, req, &status); err != nil {
			if code == http.StatusNotFound {
				return &playback.PrequeueStatusResponse{Status: playback.PrequeueStatusFailed, Error: "prequeue expired"}
			}
			log.Printf("[jellyfin-bridge] prequeue status: %v", err)
		} else {
			if status.Status == playback.PrequeueStatusExpired {
				status.Status = playback.PrequeueStatusFailed
			}
			published := status // readers get their own copy
			sess.mu.Lock()
			sess.status = &published
			if status.Duration > 0 {
				sess.duration = status.Duration
			}
			sess.mu.Unlock()
			if status.Status == playback.PrequeueStatusReady || status.Status == playback.PrequeueStatusFailed {
				return &status
			}
		}
		if time.Now().After(deadline) {
			return &status
		}
		select {
		case <-ctx.Done():
			return &status
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// vodMediaSource describes the stream to the client. jellyfin-web always gets
// an HLS transcode URL (browsers cannot play MKV/HEVC/TrueHD directly); the
// bridge's HLS endpoint creates the mediastorm session lazily.
func (s *Server) vodMediaSource(r *http.Request, p *principal, sess *playSession, status *playback.PrequeueStatusResponse, req playbackInfoRequest) dto.MediaSourceInfo {
	streams := mediaStreamsFromStatus(status)
	probe := s.probeMedia(r.Context(), p, sess, status)
	s.applyClientCaps(p, sess, req)
	applyProbe(streams, probe)
	var runtime *int64
	if status != nil && status.Duration > 0 {
		runtime = int64Ptr(secondsToTicks(status.Duration))
	} else if probe != nil && probe.DurationSeconds > 0 {
		runtime = int64Ptr(secondsToTicks(probe.DurationSeconds))
	} else if ref := sess.Ref; ref.Kind == refMovie || ref.Kind == refEpisode {
		if item, ok := s.itemByID(r.Context(), p, nil, sess.ItemID, false); ok && item.RunTimeTicks != nil {
			runtime = item.RunTimeTicks
		}
	}

	audio := -1
	subtitle := -1
	audioFrom, subtitleFrom := "mediastorm", "mediastorm"
	if status != nil {
		audio = status.SelectedAudioTrack
		subtitle = status.SelectedSubtitleTrack
	}
	// The audio and subtitle picked earlier in the series (in a previous
	// episode or this one) win over mediastorm's own defaults (Jellyfin's
	// RememberAudioSelections and RememberSubtitleSelections).
	if remembered, ok := s.rememberedAudio(p.Profile.ID, sess.Ref, status); ok {
		audio, audioFrom = remembered, "remembered"
	}
	if remembered, ok := s.rememberedSubtitle(p.Profile.ID, sess.Ref, status); ok {
		subtitle, subtitleFrom = remembered, "remembered"
	}
	fallbackAudio, fallbackSubtitle := audio, subtitle
	if req.AudioStreamIndex != nil && *req.AudioStreamIndex >= 0 {
		audio, audioFrom = *req.AudioStreamIndex, "request"
	}
	if req.SubtitleStreamIndex != nil {
		subtitle, subtitleFrom = *req.SubtitleStreamIndex, "request"
	}
	// Without the stream's tracks the defaults above are placeholders: the
	// stream starts on mediastorm's own pick, which the first report reveals.
	tracksKnown := status != nil && len(status.AudioTracks) > 0
	sess.mu.Lock()
	sess.audioPick.handedOut(audio, fallbackAudio, audioFrom == "request", tracksKnown)
	sess.subtitlePick.handedOut(subtitle, fallbackSubtitle, subtitleFrom == "request", tracksKnown)
	sess.mu.Unlock()
	if trackLogs {
		log.Printf("[jellyfin-bridge] tracks %s (%s): default audio=%s (%s) subtitle=%s (%s); available %s",
			sess.ItemID, p.Client.Client, describeTrack(status, audio, true), audioFrom, describeTrack(status, subtitle, false), subtitleFrom, describeTracks(status))
	}
	var start int64
	if req.StartTimeTicks != nil && *req.StartTimeTicks > 0 {
		start = *req.StartTimeTicks
	}

	q := url.Values{}
	q.Set("PlaySessionId", sess.ID)
	q.Set("MediaSourceId", sess.MediaSourceID)
	q.Set("ApiKey", p.Session.Token)
	q.Set("AudioStreamIndex", strconv.Itoa(audio))
	q.Set("SubtitleStreamIndex", strconv.Itoa(subtitle))
	if start > 0 {
		q.Set("StartTimeTicks", strconv.FormatInt(start, 10))
	}
	if p.Client.DeviceID != "" {
		q.Set("DeviceId", p.Client.DeviceID)
	}
	// What keeps the client from playing the file as it is, and what the
	// HLS stream may copy (see hlsOptions).
	profile := parseClientProfile(req.DeviceProfile)
	if profile != nil {
		sess.mu.Lock()
		sess.profile = req.DeviceProfile
		sess.mu.Unlock()
	}
	container := streamContainer(status, probe)
	facts := factsFromStreams(streams, container, audio)
	facts.estimateVideoBitrate(streams, sourceBitrate(status, probe))
	reasons := profile.directPlayReasons(facts)
	limit := req.bitrateLimit(profile)
	if limit > 0 && limitedBitrate(status, probe) > limit {
		reasons = append(reasons, "ContainerBitrateExceedsLimit")
	}
	opts := hlsOptions{
		noVideoCopy: req.AllowVideoCopy != nil && !*req.AllowVideoCopy,
		noAudioCopy: req.AllowAudioCopy != nil && !*req.AllowAudioCopy,
		maxBitrate:  limit,
		reasons:     reasons,
	}
	opts.encode(q)

	for i := range streams {
		st := &streams[i]
		switch st.Type {
		case "Audio":
			st.IsDefault = st.Index == audio
		case "Subtitle":
			st.IsDefault = st.Index == subtitle
			if st.IsTextSubtitleStream {
				st.DeliveryMethod = "External"
				sq := url.Values{"ApiKey": {p.Session.Token}, "PlaySessionId": {sess.ID}}
				// As on the server, the URL's extension names the delivered
				// format: ASS/SSA go out as ASS to clients that render it
				// (jellyfin-web picks libass from the codec), every other text
				// track as WebVTT. jellyfin-web fetches the same URL with .js
				// for its JSON cues.
				ext := "vtt"
				if codec := strings.ToLower(st.Codec); codec == "ass" || codec == "ssa" {
					if takesExternalSubtitle(req.DeviceProfile, codec) {
						ext = codec
					} else {
						// Converted for this client. Unlike the server, which
						// keeps the source codec, the bridge reports webvtt:
						// an "ass" codec would send jellyfin-web's libass
						// renderer a VTT file.
						st.Codec = "webvtt"
					}
				}
				st.DeliveryURL = fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.%s?%s", sess.ItemID, sess.MediaSourceID, st.Index, ext, sq.Encode())
				st.SupportsExternalStream = true
				st.IsExternal = false
			} else {
				st.DeliveryMethod = "Encode"
			}
		}
	}

	name := "mediastorm"
	if status != nil && status.DisplayName != "" {
		name = status.DisplayName
	}
	source := dto.MediaSourceInfo{
		Protocol:               "File",
		ID:                     sess.MediaSourceID,
		Type:                   "Default",
		Container:              firstNonEmpty(container, "mkv"), // unknown: Jellyfin's usual
		Name:                   name,
		IsRemote:               false,
		RunTimeTicks:           runtime,
		SupportsTranscoding:    true,
		SupportsDirectStream:   false,
		SupportsDirectPlay:     false,
		SupportsProbing:        false,
		MediaStreams:           streams,
		MediaAttachments:       []any{},
		Formats:                []string{},
		RequiredHTTPHeaders:    map[string]string{},
		TranscodingURL:         fmt.Sprintf("/videos/%s/master.m3u8?%s", sess.ItemID, q.Encode()),
		TranscodingSubProtocol: "hls",
		TranscodingContainer:   "ts",
		VideoType:              "VideoFile",
		ETag:                   sess.MediaSourceID,
	}
	if status != nil && status.FileSize > 0 {
		source.Size = int64Ptr(status.FileSize)
	}
	if probe != nil && probe.FormatBitRate > 0 {
		source.Bitrate = intPtr(int(probe.FormatBitRate))
	}
	if audio >= 0 {
		source.DefaultAudioStreamIndex = intPtr(audio)
	}
	// Subtitles turned off by a remembered pick or the request are sent as
	// -1, like Jellyfin does; left out, clients apply their own default.
	if subtitle >= 0 || subtitleFrom != "mediastorm" {
		source.DefaultSubtitleStreamIndex = intPtr(subtitle)
	}
	source.HasSegments = mightHaveSegments(sess, probe)
	if len(reasons) == 0 && s.directPlayAllowed(r, status, req, probe.videoCodec(), audio) {
		source.SupportsDirectPlay = true
		// As on the server, a client that disallows direct streams or
		// video stream copy gets neither.
		source.SupportsDirectStream = (req.EnableDirectStream == nil || *req.EnableDirectStream) && !opts.noVideoCopy
	}
	if req.EnableTranscoding != nil && !*req.EnableTranscoding {
		source.SupportsTranscoding = false
		source.TranscodingURL, source.TranscodingSubProtocol, source.TranscodingContainer = "", "", ""
	}
	return source
}

// streamContainer is the stream's container: from the file name, else from
// the probe ("" when neither tells).
func streamContainer(status *playback.PrequeueStatusResponse, probe *mediaProbe) string {
	if c := containerFromPath(status); c != "" {
		return c
	}
	if probe != nil {
		return containerFromFormat(probe.FormatName)
	}
	return ""
}

func containerFromPath(status *playback.PrequeueStatusResponse) string {
	if status == nil {
		return ""
	}
	path := strings.ToLower(firstNonEmpty(status.DisplayName, status.StreamPath))
	if i := strings.Index(path, "?"); i >= 0 {
		path = path[:i]
	}
	for _, ext := range []string{"mkv", "mp4", "m4v", "avi", "ts", "webm", "mov"} {
		if strings.HasSuffix(path, "."+ext) {
			return ext
		}
	}
	return ""
}

// mediaStreamsFromStatus maps prequeue track info to Jellyfin MediaStreams.
// Indexes are container (ffprobe) stream numbers, which is what both
// Jellyfin clients and mediastorm's HLS audioTrack/subtitleTrack use.
func mediaStreamsFromStatus(status *playback.PrequeueStatusResponse) []dto.MediaStream {
	streams := []dto.MediaStream{}
	if status == nil {
		return streams
	}
	// The codec stays unknown until the stream is probed (applyProbe).
	video := dto.MediaStream{Type: "Video", Index: 0, DisplayTitle: "Video", IsDefault: true}
	switch {
	case status.HasDolbyVision:
		video.VideoRange, video.VideoRangeType, video.DisplayTitle = "HDR", dvRangeType(status), "Dolby Vision"
	case status.HasHDR10:
		video.VideoRange, video.VideoRangeType, video.DisplayTitle = "HDR", "HDR10", "HDR10"
	default:
		video.VideoRange, video.VideoRangeType = "SDR", "SDR"
	}
	streams = append(streams, video)
	for _, a := range status.AudioTracks {
		streams = append(streams, dto.MediaStream{
			Type:         "Audio",
			Index:        a.Index,
			Codec:        a.Codec,
			Language:     a.Language,
			Title:        a.Title,
			DisplayTitle: trackTitle(a.Language, a.Title, strings.ToUpper(a.Codec)),
			Profile:      a.Profile,
		})
	}
	for _, sub := range status.SubtitleTracks {
		idx := subtitleTrackIndex(sub)
		streams = append(streams, dto.MediaStream{
			Type:                 "Subtitle",
			Index:                idx,
			Codec:                sub.Codec,
			Language:             sub.Language,
			Title:                sub.Title,
			DisplayTitle:         trackTitle(sub.Language, sub.Title, strings.ToUpper(sub.Codec)),
			IsForced:             sub.Forced,
			IsTextSubtitleStream: !sub.IsBitmap,
		})
	}
	return streams
}

func trackTitle(lang, title, codec string) string {
	parts := []string{}
	if lang != "" && lang != "und" {
		parts = append(parts, strings.ToUpper(lang))
	}
	if title != "" {
		parts = append(parts, title)
	}
	if codec != "" {
		parts = append(parts, codec)
	}
	if len(parts) == 0 {
		return "Unknown"
	}
	return strings.Join(parts, " - ")
}
