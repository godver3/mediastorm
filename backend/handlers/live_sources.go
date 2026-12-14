package handlers

import (
	"unicode"

	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"golang.org/x/text/unicode/norm"
	"log"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
)

type resolvedM3USource struct {
	ID                  string
	ConfigIndex         int
	Name                string
	Mode                string
	PlaylistURL         string
	ManifestURL         string
	ProxyURL            string
	XtreamHost          string
	XtreamUsername      string
	XtreamPassword      string
	StalkerPortalURL    string
	StalkerMAC          string
	StalkerSerialNumber string
	StalkerDeviceID     string
	StalkerDeviceID2    string
	StalkerSignature    string
	StalkerModel        string
	StreamFormat        string
	MaxStreams          int
	HasFilterOverride   bool
	Filter              config.LiveTVFilterSettings
}

func resolvedLiveSources(src models.ResolvedLiveSource) []resolvedM3USource {
	var sources []resolvedM3USource
	usedIDs := make(map[string]bool)
	candidates := src.Sources
	if len(candidates) == 0 {
		candidates = src.PlaylistSources
	}
	for i, candidate := range candidates {
		mode := strings.TrimSpace(strings.ToLower(candidate.Mode))
		if mode == "" {
			mode = "m3u"
		}
		if mode == "hdhomerun" {
			lineup, err := config.HDHomeRunURL(candidate.HDHomeRunHost, "/lineup.m3u")
			if err != nil {
				continue
			}
			candidate.PlaylistURL = lineup
			mode = "m3u"
		}
		if mode == "m3u" && strings.TrimSpace(candidate.PlaylistURL) == "" {
			continue
		}
		if mode == "xtream" && (strings.TrimSpace(candidate.XtreamHost) == "" || strings.TrimSpace(candidate.XtreamUsername) == "" || strings.TrimSpace(candidate.XtreamPassword) == "") {
			continue
		}
		if mode == "stremio" && strings.TrimSpace(candidate.ManifestURL) == "" {
			continue
		}
		if mode == "stalker" && (strings.TrimSpace(candidate.StalkerPortalURL) == "" || strings.TrimSpace(candidate.StalkerMAC) == "") {
			continue
		}
		if candidate.Enabled != nil && !*candidate.Enabled {
			continue
		}
		id := strings.TrimSpace(candidate.ID)
		if id == "" {
			id = stableLiveSourceID(candidate.Name, liveSourceIdentity(candidate), i)
		}
		id = uniqueLiveSourceID(id, usedIDs)
		name := strings.TrimSpace(candidate.Name)
		if name == "" {
			name = fmt.Sprintf("Source %d", len(sources)+1)
		}
		var filter config.LiveTVFilterSettings
		hasFilterOverride := false
		if candidate.Filtering != nil {
			filter.EnabledCategories = candidate.Filtering.EnabledCategories
			if candidate.Filtering.MaxChannels != nil {
				filter.MaxChannels = *candidate.Filtering.MaxChannels
			}
			hasFilterOverride = candidate.Filtering.EnabledCategories != nil || candidate.Filtering.MaxChannels != nil
		} else if candidate.EnabledCategories != nil || candidate.MaxChannels != nil {
			filter.EnabledCategories = candidate.EnabledCategories
			if candidate.MaxChannels != nil {
				filter.MaxChannels = *candidate.MaxChannels
			}
			hasFilterOverride = true
		}
		sources = append(sources, resolvedM3USource{
			ID:                  id,
			ConfigIndex:         i,
			Name:                name,
			Mode:                mode,
			PlaylistURL:         strings.TrimSpace(candidate.PlaylistURL),
			ManifestURL:         strings.TrimSpace(candidate.ManifestURL),
			ProxyURL:            strings.TrimSpace(candidate.ProxyURL),
			XtreamHost:          strings.TrimSpace(candidate.XtreamHost),
			XtreamUsername:      strings.TrimSpace(candidate.XtreamUsername),
			XtreamPassword:      strings.TrimSpace(candidate.XtreamPassword),
			StalkerPortalURL:    strings.TrimSpace(candidate.StalkerPortalURL),
			StalkerMAC:          strings.TrimSpace(candidate.StalkerMAC),
			StalkerSerialNumber: strings.TrimSpace(candidate.StalkerSerialNumber),
			StalkerDeviceID:     strings.TrimSpace(candidate.StalkerDeviceID),
			StalkerDeviceID2:    strings.TrimSpace(candidate.StalkerDeviceID2),
			StalkerSignature:    strings.TrimSpace(candidate.StalkerSignature),
			StalkerModel:        strings.TrimSpace(candidate.StalkerModel),
			StreamFormat:        strings.TrimSpace(candidate.StreamFormat),
			MaxStreams:          candidate.MaxStreams,
			HasFilterOverride:   hasFilterOverride,
			Filter:              filter,
		})
	}
	if len(candidates) == 0 && strings.EqualFold(strings.TrimSpace(src.Mode), "hdhomerun") {
		lineup, err := config.HDHomeRunURL(src.HDHomeRunHost, "/lineup.m3u")
		if err != nil {
			return nil
		}
		src.PlaylistURL = lineup
	}
	if len(sources) == 0 && strings.TrimSpace(src.PlaylistURL) != "" {
		sources = append(sources, resolvedM3USource{
			ID:          "default",
			Name:        "Default",
			Mode:        "m3u",
			PlaylistURL: strings.TrimSpace(src.PlaylistURL),
			ProxyURL:    strings.TrimSpace(src.ProxyURL),
			MaxStreams:  src.MaxStreams,
		})
	}
	if len(sources) == 0 &&
		strings.EqualFold(strings.TrimSpace(src.Mode), "stremio") &&
		strings.TrimSpace(src.ManifestURL) != "" {
		sources = append(sources, resolvedM3USource{
			ID:          "default",
			Name:        "Default",
			Mode:        "stremio",
			ManifestURL: strings.TrimSpace(src.ManifestURL),
			ProxyURL:    strings.TrimSpace(src.ProxyURL),
			MaxStreams:  src.MaxStreams,
		})
	}
	if len(sources) == 0 &&
		strings.EqualFold(strings.TrimSpace(src.Mode), "stalker") &&
		strings.TrimSpace(src.StalkerPortalURL) != "" &&
		strings.TrimSpace(src.StalkerMAC) != "" {
		sources = append(sources, resolvedM3USource{
			ID: "default", Name: "Default", Mode: "stalker",
			ProxyURL:            strings.TrimSpace(src.ProxyURL),
			StalkerPortalURL:    strings.TrimSpace(src.StalkerPortalURL),
			StalkerMAC:          strings.TrimSpace(src.StalkerMAC),
			StalkerSerialNumber: strings.TrimSpace(src.StalkerSerialNumber),
			StalkerDeviceID:     strings.TrimSpace(src.StalkerDeviceID),
			StalkerDeviceID2:    strings.TrimSpace(src.StalkerDeviceID2),
			StalkerSignature:    strings.TrimSpace(src.StalkerSignature),
			StalkerModel:        strings.TrimSpace(src.StalkerModel),
			MaxStreams:          src.MaxStreams,
		})
	}
	if len(sources) == 0 &&
		strings.EqualFold(strings.TrimSpace(src.Mode), "xtream") &&
		strings.TrimSpace(src.XtreamHost) != "" &&
		strings.TrimSpace(src.XtreamUsername) != "" &&
		strings.TrimSpace(src.XtreamPassword) != "" {
		sources = append(sources, resolvedM3USource{
			ID:             "default",
			Name:           "Default",
			Mode:           "xtream",
			ProxyURL:       strings.TrimSpace(src.ProxyURL),
			XtreamHost:     strings.TrimSpace(src.XtreamHost),
			XtreamUsername: strings.TrimSpace(src.XtreamUsername),
			XtreamPassword: strings.TrimSpace(src.XtreamPassword),
			MaxStreams:     src.MaxStreams,
		})
	}
	return sources
}

func resolvedM3USources(src models.ResolvedLiveSource) []resolvedM3USource {
	var m3uSources []resolvedM3USource
	for _, source := range resolvedLiveSources(src) {
		if source.Mode == "" || source.Mode == "m3u" {
			m3uSources = append(m3uSources, source)
		}
	}
	return m3uSources
}

func liveSourceIdentity(source models.LivePlaylistSource) string {
	if strings.EqualFold(strings.TrimSpace(source.Mode), "hdhomerun") {
		lineup, _ := config.HDHomeRunURL(source.HDHomeRunHost, "/lineup.m3u")
		return lineup
	}
	if strings.EqualFold(strings.TrimSpace(source.Mode), "xtream") {
		return strings.TrimSpace(source.XtreamHost) + "|" + strings.TrimSpace(source.XtreamUsername)
	}
	if strings.EqualFold(strings.TrimSpace(source.Mode), "stremio") {
		return strings.TrimSpace(source.ManifestURL)
	}
	if strings.EqualFold(strings.TrimSpace(source.Mode), "stalker") {
		return strings.TrimSpace(source.StalkerPortalURL) + "|" + strings.TrimSpace(source.StalkerMAC)
	}
	return strings.TrimSpace(source.PlaylistURL)
}

func uniqueLiveSourceID(id string, used map[string]bool) string {
	id = strings.TrimSpace(id)
	if id == "" {
		id = "source"
	}
	if !used[id] {
		used[id] = true
		return id
	}
	suffix := 1
	candidate := fmt.Sprintf("%s-%d", id, suffix)
	for used[candidate] {
		suffix++
		candidate = fmt.Sprintf("%s-%d", id, suffix)
	}
	used[candidate] = true
	return candidate
}

func stableLiveSourceID(name, playlistURL string, index int) string {
	base := strings.ToLower(strings.TrimSpace(name))
	base = regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(base, "-")
	base = strings.Trim(base, "-")
	if base == "" {
		base = fmt.Sprintf("source-%d", index+1)
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(playlistURL)))
	return fmt.Sprintf("%s-%s", base, hex.EncodeToString(sum[:4]))
}

func liveSourceOptions(sources []resolvedM3USource) []LiveSourceOption {
	options := make([]LiveSourceOption, 0, len(sources))
	for _, src := range sources {
		options = append(options, LiveSourceOption{ID: src.ID, Name: src.Name})
	}
	return options
}

func tagChannelsWithSource(channels []LiveChannel, source resolvedM3USource, includeSourceInID bool) []LiveChannel {
	if len(channels) == 0 {
		return channels
	}
	tagged := make([]LiveChannel, len(channels))
	playlist, _ := url.Parse(source.PlaylistURL)
	isTunerLineup := playlist != nil && playlist.Path == "/lineup.m3u"
	if isTunerLineup {
		log.Printf("[hdhomerun-epg] lineup source=%q channels=%d omittedDetails=%d", source.ID, len(channels), max(0, len(channels)-100))
	}
	for i, ch := range channels {
		// HDHomeRun playlists may omit tvg-id. Give the frontend a guide lookup
		// key using the tuner callsign; XMLTV display names are indexed as aliases.
		if ch.TvgID == "" && isTunerLineup {
			ch.TvgID = ch.TvgName
			if ch.TvgID == "" {
				ch.TvgID = ch.Name
			}
			if stream, err := url.Parse(ch.URL); err == nil && isHDHomeRunStreamURL(stream) {
				number := strings.TrimPrefix(path.Base(stream.Path), "v")
				ch.TvgID = strings.TrimPrefix(ch.TvgID, number+" ")
			}
		}
		if isTunerLineup && i < 100 {
			log.Printf("[hdhomerun-epg] lineup channel source=%q name=%q tvgName=%q lookupID=%q", source.ID, ch.Name, ch.TvgName, ch.TvgID)
		}
		ch.SourceID = source.ID
		ch.SourceName = source.Name
		if includeSourceInID && source.ID != "" {
			ch.ID = source.ID + ":" + ch.ID
		}
		tagged[i] = ch
	}
	return tagged
}

func selectM3USources(sources []resolvedM3USource, sourceID string) []resolvedM3USource {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" || sourceID == "all" {
		return sources
	}
	for _, src := range sources {
		if src.ID == sourceID {
			return []resolvedM3USource{src}
		}
	}
	return nil
}

// selectLiveSourceByConfigIndex preserves the settings list position even when
// disabled or incomplete sources are omitted from the resolved source list.
func selectLiveSourceByConfigIndex(sources []resolvedM3USource, rawIndex string) []resolvedM3USource {
	index, err := strconv.Atoi(rawIndex)
	if err != nil || index < 0 {
		return nil
	}
	for _, source := range sources {
		if source.ConfigIndex == index {
			return []resolvedM3USource{source}
		}
	}
	return nil
}

// extractCategories extracts unique categories with their channel counts from a
// list of channels, in the order the provider first lists them.
func extractCategories(channels []LiveChannel) []CategoryInfo {
	var counts categoryCounter
	for _, ch := range channels {
		counts.add(ch.Group, 1)
	}
	return counts.infos()
}

// categoryCounter counts channels per category while keeping the provider's
// category order (first appearance) instead of re-sorting alphabetically.
type categoryCounter struct {
	order  []string
	counts map[string]int
}

func (c *categoryCounter) add(name string, count int) {
	if name == "" {
		return
	}
	if c.counts == nil {
		c.counts = make(map[string]int)
	}
	if _, seen := c.counts[name]; !seen {
		c.order = append(c.order, name)
	}
	c.counts[name] += count
}

func (c *categoryCounter) infos() []CategoryInfo {
	categories := make([]CategoryInfo, 0, len(c.order))
	for _, name := range c.order {
		categories = append(categories, CategoryInfo{Name: name, ChannelCount: c.counts[name]})
	}
	return categories
}

// filterChannels applies the filtering settings to a list of channels.
func filterChannels(channels []LiveChannel, filter config.LiveTVFilterSettings) []LiveChannel {
	filtered := filterChannelsByEnabledCategories(channels, filter.EnabledCategories)
	if filter.MaxChannels > 0 && len(filtered) > filter.MaxChannels {
		filtered = filtered[:filter.MaxChannels]
	}
	return filtered
}

func filterChannelsByEnabledCategories(channels []LiveChannel, enabledCategories []string) []LiveChannel {
	if len(channels) == 0 {
		return channels
	}

	var filtered []LiveChannel
	if len(enabledCategories) > 0 {
		enabledSet := make(map[string]bool)
		for _, cat := range enabledCategories {
			enabledSet[cat] = true
		}
		for _, ch := range channels {
			if enabledSet[ch.Group] {
				filtered = append(filtered, ch)
			}
		}
	} else {
		filtered = channels
	}
	return filtered
}

func filterChannelsByRequestedCategories(channels []LiveChannel, categories, favoriteIDs []string, sourceID string, includeSourceInID bool) []LiveChannel {
	if len(channels) == 0 || len(categories) == 0 {
		return channels
	}
	selected := make(map[string]struct{}, len(categories))
	for _, category := range categories {
		selected[strings.TrimSpace(category)] = struct{}{}
	}
	hasValidSelection := false
	for _, channel := range channels {
		if _, ok := selected[channel.Group]; ok {
			hasValidSelection = true
			break
		}
	}
	if !hasValidSelection {
		return channels
	}
	filtered := make([]LiveChannel, 0, len(channels))
	for _, channel := range channels {
		_, categorySelected := selected[channel.Group]
		favoriteID := channel.ID
		if includeSourceInID && sourceID != "" {
			favoriteID = sourceID + ":" + favoriteID
		}
		favorite := false
		for _, requestedFavoriteID := range favoriteIDs {
			if requestedFavoriteID == favoriteID {
				favorite = true
				break
			}
		}
		if categorySelected || favorite {
			filtered = append(filtered, channel)
		}
	}
	return filtered
}

// liveSearchKey reduces text to lowercase letters and digits (after NFKC, so
// "ᴴᴰ" is "hd"). Voice dictation on tvOS sends "TSN" as e.g. "T. S. N." or with
// an invisible placeholder, which a plain substring test never matched.
func liveSearchKey(text string) string {
	var b strings.Builder
	for _, r := range norm.NFKC.String(text) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// liveProgramSearchWindow is how far ahead a channel search looks in the guide:
// "Saturday night" at 9 PM should find the NBC stations airing SNL at 11:30,
// not only channels whose current or next programme matches.
const liveProgramSearchWindow = 24 * time.Hour
