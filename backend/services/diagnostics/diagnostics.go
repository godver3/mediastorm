// Package diagnostics evaluates whether an instance is configured so that
// users can actually find and play content, and explains what to fix when it
// is not. Evaluate is pure: callers gather live state (profiles, debrid
// account status, libraries) and pass it in, which keeps every rule testable.
package diagnostics

import (
	"fmt"
	"sort"
	"strings"

	"novastream/config"
	"novastream/services/usenetengine"
)

// Severity ranks an issue. Blockers mean users cannot find or play content.
type Severity string

const (
	SeverityBlocker Severity = "blocker"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// Issue is one troubleshooter finding.
type Issue struct {
	ID       string   `json:"id"`
	Severity Severity `json:"severity"`
	Title    string   `json:"title"`
	Detail   string   `json:"detail"`
	// FixPath is relative to the admin base path, e.g. "settings#indexers".
	FixPath string `json:"fixPath,omitempty"`
	FixText string `json:"fixText,omitempty"`
}

// Profile is the subset of a profile the rules need.
type Profile struct {
	ID               string
	Name             string
	IsKids           bool
	KidsMode         string
	KidsAllowedLists int
}

// DebridAccount is the live account state of one enabled debrid provider.
type DebridAccount struct {
	Name          string
	PremiumActive bool
	IsLifetime    bool
	HasExpiry     bool
	DaysRemaining int
	Error         string
}

// Input is everything Evaluate looks at.
type Input struct {
	Settings        config.Settings
	Profiles        []Profile
	DefaultPassword bool
	LocalLibraries  int
	// Debrid is nil when live account status was not checked.
	Debrid []DebridAccount
}

// Report is the troubleshooter result, blockers first.
type Report struct {
	Issues   []Issue `json:"issues"`
	Blockers int     `json:"blockers"`
	Warnings int     `json:"warnings"`
}

// Direct-stream scraper types return results that search runs for even with
// no debrid provider (services/debrid/search.go hasActiveDirectStreamScrapers).
var directStreamScraperTypes = map[string]bool{
	"aiostreams": true, "stremio-direct": true, "comet": true, "mediafusion": true, "internetarchive": true,
}

// Paths describes which content paths a (profile-scoped) config provides.
type Paths struct {
	UsesUsenet bool
	UsesDebrid bool

	Indexers       int // enabled newznab/torznab indexers
	NNTPProviders  int
	Engines        int // enabled external usenet engines with a base URL
	Scrapers       int
	DirectScrapers int
	DebridAccounts int // enabled debrid providers with an API key
}

// UsenetSearch reports whether usenet releases can be found.
func (p Paths) UsenetSearch() bool { return p.Indexers > 0 }

// UsenetStream reports whether found usenet releases can be streamed.
func (p Paths) UsenetStream() bool { return p.NNTPProviders > 0 || p.Engines > 0 }

// DebridSearch reports whether torrent/addon releases can be found.
func (p Paths) DebridSearch() bool { return p.Scrapers > 0 }

// DebridStream reports whether found torrent/addon releases can be streamed.
func (p Paths) DebridStream() bool { return p.DebridAccounts > 0 || p.DirectScrapers > 0 }

// UsenetPlayable reports whether the usenet path works end to end.
func (p Paths) UsenetPlayable() bool { return p.UsesUsenet && p.UsenetSearch() && p.UsenetStream() }

// DebridPlayable reports whether the debrid path works end to end.
func (p Paths) DebridPlayable() bool {
	return p.UsesDebrid && p.DebridSearch() && p.DebridStream()
}

// Playable reports whether any path in the current mode works end to end.
// Hybrid needs either path, not both.
func (p Paths) Playable() bool { return p.UsenetPlayable() || p.DebridPlayable() }

// Searchable reports whether the current mode has any search source.
func (p Paths) Searchable() bool {
	return (p.UsesUsenet && p.UsenetSearch()) || (p.UsesDebrid && p.DebridSearch())
}

// UsableSearch reports whether there is a search source whose results can be
// streamed. When no path can stream yet it falls back to Searchable, so setup
// screens still show search sources as configured before a provider is added.
func (p Paths) UsableSearch() bool {
	usenetStreams := p.UsesUsenet && p.UsenetStream()
	debridStreams := p.UsesDebrid && p.DebridStream()
	if !usenetStreams && !debridStreams {
		return p.Searchable()
	}
	return (usenetStreams && p.UsenetSearch()) || (debridStreams && p.DebridSearch())
}

// Streamable reports whether the current mode has any streaming provider.
func (p Paths) Streamable() bool {
	return (p.UsesUsenet && p.UsenetStream()) || (p.UsesDebrid && p.DebridStream())
}

// ModeUses mirrors services/indexer shouldUseUsenet/shouldUseDebrid: an empty
// mode searches usenet only.
func ModeUses(mode config.StreamingServiceMode) (usenet, debrid bool) {
	switch strings.ToLower(strings.TrimSpace(string(mode))) {
	case "", string(config.StreamingServiceModeUsenet):
		return true, false
	case string(config.StreamingServiceModeDebrid):
		return false, true
	case string(config.StreamingServiceModeHybrid):
		return true, true
	}
	return false, false
}

// PathsFor counts the sources available to profileID. An empty profileID
// evaluates the global config without profile scoping.
func PathsFor(settings config.Settings, profileID string) Paths {
	if profileID != "" {
		settings = config.FilterSettingsForProfile(settings, profileID)
	}
	var p Paths
	p.UsesUsenet, p.UsesDebrid = ModeUses(settings.Streaming.ServiceMode)
	for _, idx := range settings.Indexers {
		t := strings.ToLower(strings.TrimSpace(idx.Type))
		if idx.Enabled && (t == "" || t == "newznab" || t == "torznab") {
			p.Indexers++
		}
	}
	for _, u := range settings.Usenet {
		if u.Enabled {
			p.NNTPProviders++
		}
	}
	p.Engines = len(usenetengine.EnabledEngines(settings, profileID))
	for _, s := range settings.TorrentScrapers {
		if !s.Enabled {
			continue
		}
		p.Scrapers++
		if directStreamScraperTypes[strings.ToLower(strings.TrimSpace(s.Type))] {
			p.DirectScrapers++
		}
	}
	for _, d := range settings.Streaming.DebridProviders {
		if d.Enabled && strings.TrimSpace(d.APIKey) != "" {
			p.DebridAccounts++
		}
	}
	return p
}

// HasMetadata reports whether search has a metadata provider: TMDB or TVDB.
func HasMetadata(settings config.Settings) bool {
	return strings.TrimSpace(settings.Metadata.TMDBAPIKey) != "" || strings.TrimSpace(settings.Metadata.TVDBAPIKey) != ""
}

// Evaluate runs every rule.
func Evaluate(in Input) Report {
	var issues []Issue
	add := func(i Issue) { issues = append(issues, i) }
	s := in.Settings

	// Metadata.
	tmdb := strings.TrimSpace(s.Metadata.TMDBAPIKey) != ""
	tvdb := strings.TrimSpace(s.Metadata.TVDBAPIKey) != ""
	switch {
	case !tmdb && !tvdb:
		add(Issue{ID: "metadata-missing", Severity: SeverityBlocker,
			Title:   "No metadata provider",
			Detail:  "Neither a TMDB nor a TVDB API key is set, so search returns nothing and details pages are empty.",
			FixPath: "settings#metadata", FixText: "Add a TMDB key"})
	case !tmdb:
		add(Issue{ID: "metadata-no-tmdb", Severity: SeverityWarning,
			Title:   "No TMDB API key",
			Detail:  "TVDB covers search, but actor search, country charts, release dates and TMDB shelves need a TMDB key.",
			FixPath: "settings#metadata", FixText: "Add a TMDB key"})
	}

	// Content paths, globally and per profile.
	global := PathsFor(s, "")
	hasLibraries := in.LocalLibraries > 0
	if !global.Playable() {
		sev := SeverityBlocker
		detail := describeMissing(global)
		if hasLibraries {
			sev = SeverityWarning
			detail += " Local libraries still play, but nothing else can be found or streamed."
		}
		add(Issue{ID: "no-content-path", Severity: sev,
			Title:   "Nothing can be searched and streamed",
			Detail:  detail,
			FixPath: "settings#sources", FixText: "Configure sources"})
	} else {
		var blocked []string
		for _, prof := range in.Profiles {
			if !PathsFor(s, prof.ID).Playable() {
				blocked = append(blocked, profileLabel(prof))
			}
		}
		if len(blocked) > 0 {
			sev := SeverityBlocker
			if hasLibraries {
				sev = SeverityWarning
			}
			add(Issue{ID: "profile-no-sources", Severity: sev,
				Title:   pluralTitle(len(blocked), "profile has", "profiles have") + " no usable sources",
				Detail:  fmt.Sprintf("Source profile restrictions leave %s without a working search and streaming path.", strings.Join(blocked, ", ")),
				FixPath: "settings#sources", FixText: "Review allowed profiles"})
		}
		if global.UsesDebrid && global.DebridSearch() && global.DebridAccounts == 0 && global.DirectScrapers > 0 && !global.UsenetPlayable() {
			add(Issue{ID: "debrid-direct-only", Severity: SeverityWarning,
				Title:   "Only direct-stream scrapers, no debrid account",
				Detail:  "Search runs through direct-stream addons only. Torrent results from other scrapers cannot be streamed without a debrid account.",
				FixPath: "settings#debridProviders", FixText: "Add a debrid provider"})
		}
	}

	// Enabled sources the current mode never uses.
	if !global.UsesDebrid && (global.DebridAccounts > 0 || global.Scrapers > 0) {
		add(Issue{ID: "unused-debrid-sources", Severity: SeverityInfo,
			Title:   "Debrid sources are enabled but unused",
			Detail:  fmt.Sprintf("Service mode %q does not search torrent scrapers or use debrid providers. Switch to hybrid to use them.", modeLabel(s.Streaming.ServiceMode)),
			FixPath: "settings#streaming", FixText: "Change service mode"})
	}
	if !global.UsesUsenet && (global.Indexers > 0 || global.NNTPProviders > 0 || global.Engines > 0) {
		add(Issue{ID: "unused-usenet-sources", Severity: SeverityInfo,
			Title:   "Usenet sources are enabled but unused",
			Detail:  fmt.Sprintf("Service mode %q does not search indexers (including torznab) or use usenet. Switch to hybrid to use them.", modeLabel(s.Streaming.ServiceMode)),
			FixPath: "settings#streaming", FixText: "Change service mode"})
	}

	// Live debrid account state.
	if in.Debrid != nil {
		failing := 0
		for _, d := range in.Debrid {
			switch {
			case d.Error != "":
				failing++
				add(Issue{ID: "debrid-error-" + slug(d.Name), Severity: SeverityWarning,
					Title:   d.Name + " is not responding",
					Detail:  "Account check failed: " + d.Error,
					FixPath: "settings#debridProviders", FixText: "Check the API key"})
			case !d.PremiumActive && !d.IsLifetime:
				failing++
				add(Issue{ID: "debrid-expired-" + slug(d.Name), Severity: SeverityWarning,
					Title:   d.Name + " premium is not active",
					Detail:  "Without premium this provider cannot stream cached torrents.",
					FixPath: "settings#debridProviders", FixText: "Renew or disable it"})
			case d.HasExpiry && !d.IsLifetime && d.DaysRemaining <= 7:
				add(Issue{ID: "debrid-expiring-" + slug(d.Name), Severity: SeverityWarning,
					Title:  fmt.Sprintf("%s premium ends in %d %s", d.Name, d.DaysRemaining, plural(d.DaysRemaining, "day", "days")),
					Detail: "Renew it to keep debrid streaming working."})
			}
		}
		if len(in.Debrid) > 0 && failing == len(in.Debrid) && global.Playable() &&
			!global.UsenetPlayable() && global.DirectScrapers == 0 {
			add(Issue{ID: "debrid-all-failing", Severity: SeverityBlocker,
				Title:   "Every debrid provider is failing",
				Detail:  "Debrid is the only streaming path in this configuration, and no provider has a working premium account right now.",
				FixPath: "settings#debridProviders", FixText: "Check debrid providers"})
		}
	}

	// Profiles.
	if len(in.Profiles) == 0 {
		add(Issue{ID: "no-profiles", Severity: SeverityBlocker,
			Title:   "No profiles",
			Detail:  "Apps need at least one profile to sign in to.",
			FixPath: "accounts", FixText: "Create a profile"})
	}
	for _, prof := range in.Profiles {
		if prof.IsKids && strings.EqualFold(strings.TrimSpace(prof.KidsMode), "content_list") && prof.KidsAllowedLists == 0 {
			add(Issue{ID: "kids-empty-list-" + slug(prof.ID), Severity: SeverityBlocker,
				Title:   profileLabel(prof) + " can see nothing",
				Detail:  "This kids profile only allows titles from content lists, and none are set.",
				FixPath: "kids-settings", FixText: "Add allowed lists"})
		}
	}

	// Home.
	if len(s.HomeShelves.Shelves) > 0 {
		enabled := 0
		for _, sh := range s.HomeShelves.Shelves {
			if sh.Enabled {
				enabled++
			}
		}
		if enabled == 0 {
			add(Issue{ID: "home-empty", Severity: SeverityWarning,
				Title:   "Every Home shelf is disabled",
				Detail:  "Apps open to an empty Home screen.",
				FixPath: "settings#homeShelves", FixText: "Enable shelves"})
		}
	}

	if in.DefaultPassword {
		add(Issue{ID: "default-password", Severity: SeverityWarning,
			Title:   "Default admin password",
			Detail:  "The master account still uses the default password.",
			FixPath: "accounts", FixText: "Change password"})
	}

	return newReport(issues)
}

func newReport(issues []Issue) Report {
	rank := map[Severity]int{SeverityBlocker: 0, SeverityWarning: 1, SeverityInfo: 2}
	sort.SliceStable(issues, func(i, j int) bool { return rank[issues[i].Severity] < rank[issues[j].Severity] })
	r := Report{Issues: issues}
	if r.Issues == nil {
		r.Issues = []Issue{}
	}
	for _, i := range issues {
		switch i.Severity {
		case SeverityBlocker:
			r.Blockers++
		case SeverityWarning:
			r.Warnings++
		}
	}
	return r
}

// describeMissing explains, per mode, what each path lacks.
func describeMissing(p Paths) string {
	var parts []string
	if p.UsesUsenet {
		var need []string
		if !p.UsenetSearch() {
			need = append(need, "an indexer")
		}
		if !p.UsenetStream() {
			need = append(need, "a usenet provider or external engine")
		}
		parts = append(parts, "Usenet needs "+strings.Join(need, " and ")+".")
	}
	if p.UsesDebrid {
		var need []string
		if !p.DebridSearch() {
			need = append(need, "a torrent scraper")
		}
		if !p.DebridStream() {
			need = append(need, "a debrid provider")
		}
		parts = append(parts, "Debrid needs "+strings.Join(need, " and ")+".")
	}
	if len(parts) == 0 {
		return "The streaming service mode is not recognised."
	}
	return strings.Join(parts, " ")
}

func modeLabel(mode config.StreamingServiceMode) string {
	if strings.TrimSpace(string(mode)) == "" {
		return "usenet"
	}
	return string(mode)
}

func profileLabel(p Profile) string {
	if strings.TrimSpace(p.Name) != "" {
		return p.Name
	}
	return p.ID
}

func pluralTitle(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func slug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}
