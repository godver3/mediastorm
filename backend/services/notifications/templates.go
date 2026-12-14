package notifications

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"novastream/models"
)

func templateValues(event models.NotificationEvent) map[string]string {
	title := event.Title
	if event.MediaType == "episode" && event.SeriesTitle != "" {
		title = event.SeriesTitle
	}
	episode := ""
	if event.SeasonNumber > 0 || event.EpisodeNumber > 0 {
		episode = fmt.Sprintf("S%02dE%02d", event.SeasonNumber, event.EpisodeNumber)
		if event.EpisodeTitle != "" {
			episode += " · " + event.EpisodeTitle
		}
	}
	mediaLabel := event.MediaType
	if mediaLabel != "" {
		mediaLabel = strings.ToUpper(mediaLabel[:1]) + mediaLabel[1:]
	}
	if episode != "" {
		mediaLabel += " · " + episode
	}
	percent := ""
	progressLabel := ""
	if event.Type != models.NotificationEventWatchWatched &&
		(event.Type == models.NotificationEventWatchProgress || event.Percent > 0) {
		displayPercent := max(event.Percent, 0)
		percent = strconv.FormatFloat(displayPercent, 'f', 0, 64)
		progressLabel = " · " + percent + "%"
	}
	releaseLabel := ""
	if event.ReleaseType != "" || event.ReleaseDate != "" {
		releaseLabel = " · " + strings.TrimSpace(strings.Join(nonEmpty(releaseTypeLabel(event.ReleaseType), event.ReleaseDate), " · "))
	}
	return map[string]string{
		"event":         event.Type,
		"eventLabel":    eventLabel(event.Type),
		"profileName":   strings.TrimSpace(event.ProfileName),
		"deviceName":    strings.TrimSpace(event.DeviceName),
		"title":         title,
		"year":          optionalInt(event.Year),
		"mediaType":     event.MediaType,
		"mediaLabel":    mediaLabel,
		"seriesTitle":   event.SeriesTitle,
		"episodeTitle":  event.EpisodeTitle,
		"episode":       episode,
		"season":        optionalInt(event.SeasonNumber),
		"episodeNumber": optionalInt(event.EpisodeNumber),
		"percent":       percent,
		"progressLabel": progressLabel,
		"releaseType":   releaseTypeLabel(event.ReleaseType),
		"releaseDate":   event.ReleaseDate,
		"releaseLabel":  releaseLabel,
		"source":        event.Source,
		"rank":          optionalInt(event.SourceRank),
		"posterUrl":     event.PosterURL,
	}
}

func render(template string, values map[string]string) string {
	result := template
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		result = strings.ReplaceAll(result, "{{"+key+"}}", values[key])
	}
	return strings.TrimSpace(result)
}

// sameHostRedirect refuses redirects that leave the configured webhook host, so
// a destination cannot bounce deliveries to a different (e.g. internal) host.
func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("stopped after 5 redirects")
	}
	if !sameRedirectHost(req.URL, via[0].URL) {
		return errors.New("webhook redirected to a different host")
	}
	return nil
}

// sameRedirectHost compares hostnames case-insensitively with default ports
// normalised, and treats discord.com and discordapp.com (and their
// subdomains) as one host.
func sameRedirectHost(a, b *url.URL) bool {
	ha, hb := strings.ToLower(a.Hostname()), strings.ToLower(b.Hostname())
	if ha != hb && !(isDiscordHost(ha) && isDiscordHost(hb)) {
		return false
	}
	// Same port, or each on its scheme's default port (http->https upgrade).
	return effectivePort(a) == effectivePort(b) || (defaultPort(a) && defaultPort(b))
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return "443"
}

func defaultPort(u *url.URL) bool {
	p := effectivePort(u)
	return (strings.EqualFold(u.Scheme, "http") && p == "80") || (strings.EqualFold(u.Scheme, "https") && p == "443")
}

func isDiscordHost(host string) bool {
	host = strings.ToLower(host)
	for _, d := range []string{"discord.com", "discordapp.com"} {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

func validateDestination(kind, rawURL string) error {
	parsed, err := url.ParseRequestURI(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return errors.New("a valid HTTP or HTTPS webhook URL is required")
	}
	if parsed.User != nil {
		return errors.New("webhook URLs cannot contain user information")
	}
	if kind == models.NotificationChannelDiscord {
		host := strings.ToLower(parsed.Hostname())
		if host != "discord.com" && host != "discordapp.com" {
			return errors.New("Discord webhooks must use discord.com")
		}
		if !strings.HasPrefix(parsed.Path, "/api/webhooks/") {
			return errors.New("invalid Discord webhook URL")
		}
	}
	return nil
}

func normalizeEvents(events []string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(events))
	for _, event := range events {
		event = strings.TrimSpace(event)
		if validEvents[event] && !seen[event] {
			seen[event] = true
			result = append(result, event)
		}
	}
	sort.Strings(result)
	return result
}

func normalizeReleaseTypes(releaseTypes []string) []string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(releaseTypes))
	for _, releaseType := range releaseTypes {
		canonical := validReleaseTypes[strings.ToLower(strings.TrimSpace(releaseType))]
		if canonical != "" && !seen[canonical] {
			seen[canonical] = true
			result = append(result, canonical)
		}
	}
	sort.Strings(result)
	return result
}

func releaseTypeLabel(releaseType string) string {
	switch strings.ToLower(strings.TrimSpace(releaseType)) {
	case "digital":
		return "Digital"
	case "physical":
		return "Physical"
	case "theatrical":
		return "Theatrical"
	case "theatricallimited":
		return "Limited Theatrical"
	case "premiere":
		return "Premiere"
	case "tv":
		return "TV"
	case "availability":
		return "Available"
	default:
		return strings.TrimSpace(releaseType)
	}
}

func channelAcceptsRelease(channel models.NotificationChannel, event models.NotificationEvent) bool {
	if event.Type != models.NotificationEventRelease {
		return true
	}
	releaseTypes := channel.ReleaseTypes
	if releaseTypes == nil {
		releaseTypes = defaultReleaseTypes
	}
	if !contains(releaseTypes, event.ReleaseType) {
		return false
	}
	if event.Source == "watchlist" {
		return channel.NotifyWatchlist
	}
	if event.Source == "top-trending" || event.Source == "trending" {
		return channel.NotifyTrending && event.SourceRank > 0 && event.SourceRank <= channel.TrendingLimit
	}
	return false
}

func releaseObservationKey(item models.CalendarItem) string {
	source := item.Source
	if source == "top-trending" || source == "trending" {
		source = "trending"
	}
	return strings.Join([]string{source, item.MediaType, fallbackMediaIdentity(item.Title, item.Year),
		item.ReleaseType, item.AirDate,
		strconv.Itoa(item.SeasonNumber), strconv.Itoa(item.EpisodeNumber)}, "|")
}

func releaseEventIdentity(event models.NotificationEvent) string {
	return releaseEventIdentities(event)[0]
}

func releaseEventIdentities(event models.NotificationEvent) []string {
	identities := mediaIdentityAliases(event.ExternalIDs, event.Title, event.Year)
	result := make([]string, 0, len(identities))
	for _, identity := range identities {
		result = append(result, strings.Join([]string{
			event.MediaType, identity, event.ReleaseType, event.ReleaseDate,
			strconv.Itoa(event.SeasonNumber), strconv.Itoa(event.EpisodeNumber),
		}, "|"))
		// Also claim a short-lived media-level identity so an availability
		// status snapshot and its detailed calendar release cannot notify twice
		// during the same transition.
		result = append(result, strings.Join([]string{
			event.MediaType, identity, "available",
			strconv.Itoa(event.SeasonNumber), strconv.Itoa(event.EpisodeNumber),
		}, "|"))
	}
	return result
}

func mediaIdentityAliases(externalIDs map[string]string, title string, year int) []string {
	normalized := make(map[string]string, len(externalIDs))
	for key, value := range externalIDs {
		key = strings.ToLower(strings.TrimSpace(key))
		key = strings.TrimSuffix(strings.ReplaceAll(strings.ReplaceAll(key, "_", ""), "-", ""), "id")
		if value = strings.TrimSpace(value); value != "" {
			normalized[key] = strings.ToLower(value)
		}
	}
	identities := make([]string, 0, 4)
	for _, provider := range []string{"tmdb", "tvdb", "imdb"} {
		if value := normalized[provider]; value != "" {
			identities = append(identities, provider+":"+value)
		}
	}
	return append(identities, fallbackMediaIdentity(title, year))
}

func fallbackMediaIdentity(title string, year int) string {
	return "title:" + strings.ToLower(strings.Join(strings.Fields(title), " ")) + ":" + strconv.Itoa(year)
}

func playbackTitle(update models.PlaybackProgressUpdate) string {
	if update.MediaType == "episode" {
		return firstNonEmpty(update.SeriesName, update.EpisodeName, update.ItemID)
	}
	return firstNonEmpty(update.MovieName, update.ItemID)
}

func notificationPlaybackKey(update models.PlaybackProgressUpdate) string {
	return strings.ToLower(strings.TrimSpace(update.MediaType)) + ":" +
		url.QueryEscape(strings.TrimSpace(update.ItemID))
}

func eventLabel(event string) string {
	switch event {
	case models.NotificationEventWatchStarted:
		return "Started watching"
	case models.NotificationEventWatchProgress:
		return "Watching"
	case models.NotificationEventWatchResumed:
		return "Resumed"
	case models.NotificationEventWatchWatched:
		return "Watched"
	case models.NotificationEventRelease:
		return "Now available"
	case models.NotificationEventSystemStartup:
		return "Server started"
	case models.NotificationEventSystemShutdown:
		return "Server shutting down"
	default:
		return event
	}
}

func withoutPoster(event models.NotificationEvent) models.NotificationEvent {
	event.PosterURL = ""
	return event
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func countSystemEvents(events []string) int {
	count := 0
	for _, event := range events {
		if event == models.NotificationEventSystemStartup ||
			event == models.NotificationEventSystemShutdown {
			count++
		}
	}
	return count
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func notificationReleaseArtwork(item models.CalendarItem) string {
	if item.MediaType == "episode" || item.MediaType == "series" || item.MediaType == "show" || item.MediaType == "tv" {
		candidates := []string{item.TextBackdropURL, item.BackdropURL}
		candidates = append(candidates, item.BackdropURLs...)
		candidates = append(candidates, item.TextPosterURL, item.PosterURL)
		return firstNonEmpty(candidates...)
	}
	candidates := []string{item.TextPosterURL, item.PosterURL, item.TextBackdropURL, item.BackdropURL}
	candidates = append(candidates, item.BackdropURLs...)
	return firstNonEmpty(candidates...)
}

func optionalInt(value int) string {
	if value == 0 {
		return ""
	}
	return strconv.Itoa(value)
}

func nonEmpty(values ...string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			result = append(result, strings.TrimSpace(value))
		}
	}
	return result
}

func publicHTTPURL(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return ""
	}
	return parsed.String()
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
