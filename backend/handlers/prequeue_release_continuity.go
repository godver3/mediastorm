package handlers

import (
	"context"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"novastream/internal/arr"
	"novastream/internal/datastore"
	"novastream/models"
	"novastream/services/playback"
)

// Release continuity ("prefer same release as last episode").
//
// When enabled, a series prequeue moves candidates from the release group
// (and, more strongly, the same group + source + resolution) that the profile
// last got for that series to the front of the ranked list. Episodes of one
// show then keep coming from the same release line instead of flipping between
// groups whenever another group happens to win on Resolution or Size for a
// single episode. The very same release (a season pack carries one title for
// every episode) comes first of all. Releases without a group, such as many
// season packs, are matched on their title line instead: the show name plus
// the quality part of the title, with the episode number and name left out.
// When no candidate matches, the normal ranking is untouched.

// releaseFingerprint is the part of a release that identifies its "line":
// who released it and how it was captured.
type releaseFingerprint struct {
	Group      string // lower-cased release group, e.g. "btw"
	Source     int    // arr source class (WEB-DL, WEBRip, HDTV, ...); 0 = unknown
	Resolution int    // vertical resolution; 0 = unknown
	Exact      string // normalized full title, to find the very same release
	Line       string // normalized title without episode number and name
	Title      string // original release title, for logging
}

func (f releaseFingerprint) valid() bool { return f.Group != "" || f.Line != "" }

// describe names the release line for logs.
func (f releaseFingerprint) describe() string {
	if f.Group != "" {
		return "group " + `"` + f.Group + `"`
	}
	return "title line " + `"` + f.Line + `"`
}

var (
	releaseTitleExtension         = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|m4v|ts|nzb|torrent)$`)
	releasePostedSubject          = regexp.MustCompile(`^\s*\[\s*\d+\s*[/ ]\s*\d+\s*\]\s*-?\s*(?:"([^"]+)"|'(.+)')`)
	releasePostedFileEnding       = regexp.MustCompile(`(?i)\.(par2|vol\d+\+\d+\.par2|part\d+\.rar|rar|r\d{2}|\d{3}|mkv|mp4|avi|m4v|ts)$`)
	releaseTitleTrailingExtension = regexp.MustCompile(` (mkv|mp4|avi|m4v)$`)
	releaseTitleSeparator         = regexp.MustCompile(`[\s._\-()\[\]{}+,]+`)
	// releaseEpisodeMarker finds where the episode number sits in a title.
	releaseEpisodeMarker = regexp.MustCompile(`\b(s\d{1,3} ?e\d{1,4}(?: ?e?\d{1,4})*|\d{1,2}x\d{2,4}|ep(?:isode)? ?\d{1,4})\b`)
	// releaseQualityToken finds where the quality part of a title begins.
	releaseQualityToken = regexp.MustCompile(`\b(\d{3,4}[pi]|4k|uhd|web ?dl|web ?rip|web|hdtv|sdtv|pdtv|dvd ?rip|dvd|blu ?ray|bd ?rip|br ?rip|hdrip|remux|[hx] ?26[45]|hevc|avc)\b`)
)

// unwrapPostedFileName returns the release name inside a usenet post
// subject such as `[01/12] - "Show.S01E05.1080p.WEB-x265-GRP.mkv.par2"`,
// without the archive and video endings, so the group parses as "GRP"
// instead of the part counter. Other titles are returned unchanged.
func unwrapPostedFileName(title string) string {
	m := releasePostedSubject.FindStringSubmatch(title)
	if m == nil {
		return title
	}
	name := strings.TrimSpace(m[1] + m[2])
	for {
		trimmed := releasePostedFileEnding.ReplaceAllString(name, "")
		if trimmed == name {
			break
		}
		name = trimmed
	}
	if name == "" {
		return title
	}
	return name
}

func normalizeReleaseTitle(title string) string {
	title = releaseTitleExtension.ReplaceAllString(strings.TrimSpace(title), "")
	title = strings.TrimSpace(releaseTitleSeparator.ReplaceAllString(strings.ToLower(title), " "))
	// Some indexers turn "file.mkv" into "file mkv".
	return strings.TrimSpace(releaseTitleTrailingExtension.ReplaceAllString(title, ""))
}

// releaseLine keeps the show name and the quality part of a normalized title
// and drops the episode number and name between them, so the episodes of one
// group-less release line share a key. A title without an episode number (a
// season pack) is kept whole. A title missing the show name or the quality
// part has no line.
func releaseLine(normalized string) string {
	loc := releaseEpisodeMarker.FindStringIndex(normalized)
	if loc == nil {
		return normalized
	}
	show := strings.TrimSpace(normalized[:loc[0]])
	rest := normalized[loc[1]:]
	quality := ""
	if q := releaseQualityToken.FindStringIndex(rest); q != nil {
		quality = strings.TrimSpace(rest[q[0]:])
	}
	// Without a quality part the line would be just the show name and match
	// every group-less release of the show, so it is not a line at all.
	if show == "" || quality == "" {
		return ""
	}
	return show + " ~ " + quality
}

// fingerprintRelease extracts the release group, source and resolution from a
// release title using the Sonarr-compatible parser, which also strips
// re-poster suffixes such as "-Obfuscated". Releases without a group keep
// their title line for matching.
func fingerprintRelease(title string) releaseFingerprint {
	title = strings.TrimSpace(title)
	if title == "" {
		return releaseFingerprint{}
	}
	name := unwrapPostedFileName(title)
	rel := arr.Parse(arr.AppSonarr, name)
	fp := releaseFingerprint{
		Group:      strings.ToLower(strings.TrimSpace(rel.ReleaseGroup)),
		Source:     int(rel.Quality.Source),
		Resolution: rel.Quality.Resolution,
		Exact:      normalizeReleaseTitle(name),
		Title:      title,
	}
	if fp.Group == "" {
		fp.Line = releaseLine(fp.Exact)
	}
	return fp
}

// continuityTier scores how closely a candidate continues the previous
// release: 4 = the very same release; 3 = same group, source and resolution
// (or, without a group, the same title line); 2 = same group and source;
// 1 = same group only; 0 = no match.
func continuityTier(prev, candidate releaseFingerprint) int {
	if !prev.valid() {
		return 0
	}
	if prev.Exact != "" && candidate.Exact == prev.Exact {
		return 4
	}
	if prev.Group == "" {
		if candidate.Group == "" && candidate.Line == prev.Line {
			return 3
		}
		return 0
	}
	if candidate.Group != prev.Group {
		return 0
	}
	if prev.Source == 0 || candidate.Source != prev.Source {
		return 1
	}
	if prev.Resolution == 0 || candidate.Resolution != prev.Resolution {
		return 2
	}
	return 3
}

// preferSameReleaseOrder stably reorders results so candidates continuing the
// previous release come first (best tier first). Everything else keeps its
// ranked order after them. It returns the number of matching candidates.
//
// When the search gave releases naming the series year precedence (another
// series shares the name, or a conflicting year survived; see the indexer's
// episodeYearPriority), only those are reordered and they stay ahead of the
// rest: a remembered release of the namesake series, which names no year,
// must not come back to the front.
func preferSameReleaseOrder(results []models.NZBResult, prev releaseFingerprint) ([]models.NZBResult, int) {
	if !prev.valid() || len(results) == 0 {
		return results, 0
	}
	var prioritized, rest []models.NZBResult
	for _, r := range results {
		if r.Attributes["episodeYearPriority"] == "true" {
			prioritized = append(prioritized, r)
		} else {
			rest = append(rest, r)
		}
	}
	if len(prioritized) > 0 {
		ordered, matched := continuityOrder(prioritized, prev)
		return append(ordered, rest...), matched
	}
	return continuityOrder(results, prev)
}

// continuityOrder is preferSameReleaseOrder without the year precedence.
func continuityOrder(results []models.NZBResult, prev releaseFingerprint) ([]models.NZBResult, int) {
	buckets := make([][]models.NZBResult, 5)
	for _, r := range results {
		tier := continuityTier(prev, fingerprintRelease(r.Title))
		buckets[tier] = append(buckets[tier], r)
	}
	matched := len(buckets[1]) + len(buckets[2]) + len(buckets[3]) + len(buckets[4])
	if matched == 0 {
		return results, 0
	}
	out := make([]models.NZBResult, 0, len(results))
	for tier := 4; tier >= 0; tier-- {
		out = append(out, buckets[tier]...)
	}
	return out, matched
}

type releaseContinuityRecord struct {
	fingerprint releaseFingerprint
	recordedAt  time.Time
}

// releaseContinuityStore persists remembered releases (Postgres in
// production; see datastore.ReleaseContinuityRepository).
type releaseContinuityStore interface {
	Put(ctx context.Context, rec datastore.ReleaseContinuityRecord) error
	ListRecent(ctx context.Context, limit int) ([]datastore.ReleaseContinuityRecord, error)
	PruneOldest(ctx context.Context, keep int) (int64, error)
}

// releaseContinuityMemory remembers, per profile and series, the release the
// last series prequeue or hand pick settled on. With a store set, records are
// written through to it and loaded from it at startup, so a restart keeps
// them; otherwise the lookup falls back to the persisted prequeue entries,
// which expire soon.
type releaseContinuityMemory struct {
	mu      sync.Mutex
	records map[string]releaseContinuityRecord
	store   releaseContinuityStore
	// persist runs a store write; tests replace it to run synchronously.
	persist func(func())
}

// releaseContinuityMaxRecords caps the remembered records; the oldest go first.
const releaseContinuityMaxRecords = 5000

const releaseContinuityStoreTimeout = 5 * time.Second

func newReleaseContinuityMemory() *releaseContinuityMemory {
	return &releaseContinuityMemory{
		records: make(map[string]releaseContinuityRecord),
		persist: func(fn func()) { go fn() },
	}
}

func releaseContinuityKey(titleID, userID string) string {
	return strings.TrimSpace(userID) + "\x00" + strings.TrimSpace(titleID)
}

// useStore loads the newest saved records from store and writes every new
// record through to it from now on. Records keep only the release title and
// are fingerprinted again on load.
func (m *releaseContinuityMemory) useStore(store releaseContinuityStore) {
	if m == nil || store == nil {
		return
	}
	m.mu.Lock()
	m.store = store
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), releaseContinuityStoreTimeout)
	defer cancel()
	saved, err := store.ListRecent(ctx, releaseContinuityMaxRecords)
	if err != nil {
		log.Printf("[prequeue] Prefer same release: cannot load remembered releases: %v", err)
		return
	}
	loaded := 0
	m.mu.Lock()
	for _, rec := range saved {
		fp := fingerprintRelease(rec.ReleaseTitle)
		if !fp.valid() || rec.UserID == "" || rec.TitleID == "" {
			continue
		}
		key := releaseContinuityKey(rec.TitleID, rec.UserID)
		if cur, ok := m.records[key]; ok && cur.recordedAt.After(rec.RecordedAt) {
			continue
		}
		m.records[key] = releaseContinuityRecord{fingerprint: fp, recordedAt: rec.RecordedAt}
		loaded++
	}
	m.mu.Unlock()
	log.Printf("[prequeue] Prefer same release: loaded %d remembered release(s)", loaded)
}

// pruneLocked drops the oldest records down to the cap and reports whether
// any were dropped. m.mu must be held.
func (m *releaseContinuityMemory) pruneLocked() bool {
	excess := len(m.records) - releaseContinuityMaxRecords
	if excess <= 0 {
		return false
	}
	type aged struct {
		key string
		at  time.Time
	}
	all := make([]aged, 0, len(m.records))
	for key, rec := range m.records {
		all = append(all, aged{key, rec.recordedAt})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, a := range all[:excess] {
		delete(m.records, a.key)
	}
	return true
}

// writeThrough saves one record to the store, if one is set, pruning the
// store too when the memory was pruned.
func (m *releaseContinuityMemory) writeThrough(titleID, userID string, rec releaseContinuityRecord, pruned bool) {
	m.mu.Lock()
	store, persist := m.store, m.persist
	m.mu.Unlock()
	if store == nil {
		return
	}
	row := datastore.ReleaseContinuityRecord{
		UserID: userID, TitleID: titleID, ReleaseTitle: rec.fingerprint.Title, RecordedAt: rec.recordedAt,
	}
	persist(func() {
		ctx, cancel := context.WithTimeout(context.Background(), releaseContinuityStoreTimeout)
		defer cancel()
		if err := store.Put(ctx, row); err != nil {
			log.Printf("[prequeue] Prefer same release: cannot save pick for title=%s user=%s: %v", titleID, userID, err)
		}
		if pruned {
			if _, err := store.PruneOldest(ctx, releaseContinuityMaxRecords); err != nil {
				log.Printf("[prequeue] Prefer same release: cannot prune saved picks: %v", err)
			}
		}
	})
}

// record stores the release selected for a series episode. Non-series titles
// and releases without a recognisable group or title line are ignored. It
// reports whether the release was stored and what was read from its title.
func (m *releaseContinuityMemory) record(titleID, userID, mediaType string, result *models.NZBResult) (releaseFingerprint, bool) {
	fp, stored, _ := m.recordSince(titleID, userID, mediaType, result, time.Time{})
	return fp, stored
}

// recordSince is record for a pick made by work that started at startedAt:
// when a newer pick was remembered after that (a hand pick made while a
// warm-up prequeue was still resolving), the newer pick is kept and kept
// reports true. A zero startedAt always records.
func (m *releaseContinuityMemory) recordSince(titleID, userID, mediaType string, result *models.NZBResult, startedAt time.Time) (fp releaseFingerprint, stored, kept bool) {
	if m == nil || result == nil || !isSeriesMediaType(mediaType) || titleID == "" || userID == "" {
		return releaseFingerprint{}, false, false
	}
	fp = fingerprintRelease(result.Title)
	if !fp.valid() {
		return fp, false, false
	}
	key := releaseContinuityKey(titleID, userID)
	m.mu.Lock()
	if cur, ok := m.records[key]; ok && !startedAt.IsZero() && cur.recordedAt.After(startedAt) {
		m.mu.Unlock()
		return cur.fingerprint, false, true
	}
	rec := releaseContinuityRecord{fingerprint: fp, recordedAt: time.Now()}
	m.records[key] = rec
	pruned := m.pruneLocked()
	m.mu.Unlock()
	m.writeThrough(strings.TrimSpace(titleID), strings.TrimSpace(userID), rec, pruned)
	return fp, true, false
}

// recordAndLog records the release and logs the outcome for series titles,
// so logs show which release the next episode will try to continue. how
// says where the release came from ("hand pick", "prequeue pick"); startedAt
// is when that work began (zero for picks made by the viewer).
func (m *releaseContinuityMemory) recordAndLog(how, titleID, userID, mediaType string, result *models.NZBResult, startedAt time.Time) {
	if result == nil || !isSeriesMediaType(mediaType) {
		return
	}
	fp, stored, kept := m.recordSince(titleID, userID, mediaType, result, startedAt)
	switch {
	case stored:
		log.Printf("[prequeue] Prefer same release: remembered %s %s source=%d resolution=%d from %q for title=%s user=%s",
			how, fp.describe(), fp.Source, fp.Resolution, fp.Title, titleID, userID)
	case kept:
		log.Printf("[prequeue] Prefer same release: kept newer pick %q over %s %q (title=%s user=%s)",
			fp.Title, how, strings.TrimSpace(result.Title), titleID, userID)
	case strings.TrimSpace(result.Title) != "" && titleID != "" && userID != "":
		log.Printf("[prequeue] Prefer same release: %s %q has no release group or title line; not remembered (title=%s user=%s)",
			how, strings.TrimSpace(result.Title), titleID, userID)
	}
}

// lookup returns the release the profile last got for the series. When
// nothing is remembered (e.g. after a restart) it falls back to the newest
// stored prequeue entry for the series that has a selected release.
func (m *releaseContinuityMemory) lookup(titleID, userID string, store *playback.PrequeueStore) (releaseFingerprint, bool) {
	if m != nil {
		m.mu.Lock()
		rec, ok := m.records[releaseContinuityKey(titleID, userID)]
		m.mu.Unlock()
		if ok && rec.fingerprint.valid() {
			return rec.fingerprint, true
		}
	}
	if store == nil {
		return releaseFingerprint{}, false
	}
	var (
		best   releaseFingerprint
		bestAt time.Time
	)
	for _, entry := range store.ListAll() {
		if entry == nil || entry.SelectedResult == nil || entry.TitleID != titleID || entry.UserID != userID {
			continue
		}
		fp := fingerprintRelease(entry.SelectedResult.Title)
		if !fp.valid() {
			continue
		}
		if !best.valid() || entry.CreatedAt.After(bestAt) {
			best, bestAt = fp, entry.CreatedAt
		}
	}
	return best, best.valid()
}

// SetReleaseContinuityStore keeps the Prefer Same Release memory in the
// datastore, so remembered releases survive a restart.
func (h *PrequeueHandler) SetReleaseContinuityStore(store *datastore.DataStore) {
	if h == nil || store == nil {
		return
	}
	h.releaseContinuity.useStore(store.ReleaseContinuity())
}

// manualReleaseRecorder lets the playback handler report a source the viewer
// picked by hand, so the next series prequeue continues that release.
type manualReleaseRecorder interface {
	RecordManualReleasePick(titleID, userID string, result models.NZBResult)
}

// RecordManualReleasePick remembers a hand-picked release as the one to
// continue for the series. The resolve request carries no media type, so
// only titles known to be movies are skipped; a movie record is never looked
// up, because only series prequeues read this memory.
func (h *PrequeueHandler) RecordManualReleasePick(titleID, userID string, result models.NZBResult) {
	if h == nil || manualPickIsMovie(titleID, result) {
		return
	}
	h.releaseContinuity.recordAndLog("hand pick", strings.TrimSpace(titleID), strings.TrimSpace(userID), "series", &result, time.Time{})
}

func manualPickIsMovie(titleID string, result models.NZBResult) bool {
	if strings.Contains(strings.ToLower(titleID), ":movie:") {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(result.NZBIdentity().MediaType)) {
	case "movie", "movies":
		return true
	}
	return false
}

func isSeriesMediaType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "series", "tv", "show", "episode":
		return true
	}
	return false
}

// preferSameReleaseEnabled resolves the setting with the usual layering:
// global, then profile, then device.
func (h *PrequeueHandler) preferSameReleaseEnabled(userID, clientID string) bool {
	enabled := false
	if h.configManager != nil {
		if globalSettings, err := h.configManager.Load(); err == nil {
			enabled = globalSettings.Ranking.PreferSameRelease
		}
	}
	if h.userSettingsSvc != nil && userID != "" {
		if userSettings, err := h.userSettingsSvc.Get(userID); err == nil && userSettings != nil &&
			userSettings.Ranking != nil && userSettings.Ranking.PreferSameRelease != nil {
			enabled = *userSettings.Ranking.PreferSameRelease
		}
	}
	if h.clientSettingsSvc != nil && clientID != "" && userID != "" {
		if clientSettings, err := h.clientSettingsSvc.Get(clientID, userID); err == nil && clientSettings != nil &&
			clientSettings.PreferSameRelease != nil {
			enabled = *clientSettings.PreferSameRelease
		}
	}
	return enabled
}

// previousReleaseFor returns the release to continue for a series prequeue,
// or an invalid fingerprint when the setting is off or nothing is known.
func (h *PrequeueHandler) previousReleaseFor(titleID, userID, clientID, mediaType string) releaseFingerprint {
	if !isSeriesMediaType(mediaType) || !h.preferSameReleaseEnabled(userID, clientID) {
		return releaseFingerprint{}
	}
	fp, ok := h.releaseContinuity.lookup(titleID, userID, h.store)
	if !ok {
		log.Printf("[prequeue] Prefer same release: no previous release known for title=%s user=%s", titleID, userID)
		return releaseFingerprint{}
	}
	return fp
}
