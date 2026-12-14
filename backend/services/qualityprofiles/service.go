package qualityprofiles

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"novastream/internal/arr"
	"novastream/internal/arr/arrclient"
	"novastream/internal/trash"
)

// ErrNotFound is returned for unknown preset IDs.
var ErrNotFound = errors.New("quality preset not found")

// ErrStorage wraps failures of the preset store (the database), as opposed
// to invalid requests.
var ErrStorage = errors.New("quality preset storage failed")

// SourceProvider returns the configured snapshot sources.
type SourceProvider func() []Source

// Service manages presets.
type Service struct {
	store   Store
	fetcher *Fetcher
	sources SourceProvider
	now     func() time.Time
	arrHTTP func() *arrclient.Client

	mu         sync.Mutex // serializes read-modify-write of presets
	cache      sync.Map   // id -> *Active
	failed     sync.Map   // id -> failedCompile (a preset that did not compile, per generation)
	onChange   func(id string)
	inUse      atomic.Int32  // inUseUnknown, inUseNo or inUseYes
	generation atomic.Uint64 // bumped on every change (see Active)
}

// SetOnChange registers a callback run after a preset is saved or deleted
// (used to clear search and prequeue caches).
func (s *Service) SetOnChange(fn func(id string)) { s.onChange = fn }

// InUse reports whether any preset exists. It is cheap enough for hot
// paths: the answer is kept until a preset is created, changed or deleted.
func (s *Service) InUse(ctx context.Context) bool {
	switch s.inUse.Load() {
	case inUseYes:
		return true
	case inUseNo:
		return false
	}
	gen := s.generation.Load()
	presets, err := s.store.ListPresets(ctx)
	if err != nil {
		return true // unknown: let callers look
	}
	state := int32(inUseNo)
	if len(presets) > 0 {
		state = inUseYes
	}
	s.inUse.Store(state)
	if s.generation.Load() != gen {
		// A preset changed meanwhile (changed bumps the generation before
		// it resets the state): the answer may be stale.
		s.inUse.CompareAndSwap(state, inUseUnknown)
	}
	return state == inUseYes
}

const (
	inUseUnknown int32 = iota
	inUseNo
	inUseYes
)

func (s *Service) changed(id string) {
	s.generation.Add(1)
	s.inUse.Store(inUseUnknown)
	s.cache.Delete(id)
	if s.onChange != nil {
		s.onChange(id)
	}
}

// NewService creates a service. A nil store keeps presets in memory (tests).
func NewService(store Store, fetcher *Fetcher, sources SourceProvider) *Service {
	if store == nil {
		store = NewMemoryStore()
	}
	if fetcher == nil {
		fetcher = NewFetcher(store, nil)
	}
	if sources == nil {
		sources = DefaultSources
	}
	return &Service{store: store, fetcher: fetcher, sources: sources, now: time.Now}
}

// SetClock overrides the clock (tests).
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// Fetcher returns the snapshot fetcher.
func (s *Service) Fetcher() *Fetcher { return s.fetcher }

// Sources returns the configured sources.
func (s *Service) Sources() []Source { return s.sources() }

// List returns every preset.
func (s *Service) List(ctx context.Context) ([]*Preset, error) {
	return s.store.ListPresets(ctx)
}

// Get returns one preset.
func (s *Service) Get(ctx context.Context, id string) (*Preset, error) {
	p, err := s.store.GetPreset(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrStorage, err)
	}
	if p == nil {
		return nil, ErrNotFound
	}
	return p, nil
}

func (s *Service) save(ctx context.Context, p *Preset) error {
	return s.persist(ctx, p, true)
}

// persist validates and saves a preset. ranking says whether how it ranks
// changed: only then are UpdatedAt (part of search cache keys), the
// compiled preset and the search caches renewed.
func (s *Service) persist(ctx context.Context, p *Preset, ranking bool) error {
	if _, err := Resolve(p); err != nil {
		return err
	}
	if ranking {
		p.UpdatedAt = s.now()
	}
	if err := s.store.SavePreset(ctx, p); err != nil {
		return fmt.Errorf("%w: %v", ErrStorage, err)
	}
	if ranking {
		s.changed(p.ID)
	}
	return nil
}

// rankingState is everything that changes how a preset ranks or how ranked
// results are labelled. Check times, sync settings, history and upstream
// bookkeeping (commit, sources) are left out.
func rankingState(p *Preset) string {
	up := p.Upstream
	up.Commit, up.FetchedAt, up.Sources, up.FormatSources, up.Shadowed = "", time.Time{}, nil, nil, nil
	return jsonString([]any{p.App, p.Name, p.Audience, p.Fallback, up, p.Overrides, p.ReviewFormats})
}

// Mutate loads a preset, applies fn and saves it if fn succeeds.
func (s *Service) Mutate(ctx context.Context, id string, fn func(p *Preset) error) (*Preset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	before := rankingState(p)
	if err := fn(p); err != nil {
		return nil, err
	}
	if err := s.persist(ctx, p, rankingState(p) != before); err != nil {
		return nil, err
	}
	return p, nil
}

// Delete removes a preset. Presets that fell back to it get no fallback.
func (s *Service) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.Get(ctx, id); err != nil {
		return err
	}
	if err := s.store.DeletePreset(ctx, id); err != nil {
		return fmt.Errorf("%w: %v", ErrStorage, err)
	}
	s.changed(id)
	if all, err := s.store.ListPresets(ctx); err == nil {
		for _, p := range all {
			if p.Fallback == id {
				p.Fallback = ""
				if err := s.persist(ctx, p, true); err != nil {
					log.Printf("[quality-presets] clearing the fallback of %q: %v", p.DisplayName(), err)
				}
			}
		}
	}
	return nil
}

// SimpleFallback as a preset's fallback ranks with the simple ranking.
const SimpleFallback = "simple"

// MaxFallbacks is how many fallbacks a search tries after its preset.
const MaxFallbacks = 3

// validFallback checks a preset's fallback: none, the simple ranking, or
// another preset of the same app whose own fallbacks do not lead back.
func (s *Service) validFallback(ctx context.Context, p *Preset, fallback string) (string, error) {
	fallback = strings.TrimSpace(fallback)
	if fallback == "" {
		return "", nil
	}
	if strings.EqualFold(fallback, SimpleFallback) {
		return SimpleFallback, nil
	}
	if fallback == p.ID {
		return "", fmt.Errorf("a preset cannot fall back to itself")
	}
	next, err := s.Get(ctx, fallback)
	if err != nil {
		return "", fmt.Errorf("fallback preset: %w", err)
	}
	if next.App != p.App {
		return "", fmt.Errorf("the fallback must be a %s preset like %q", p.App, p.DisplayName())
	}
	// depth counts the fallback presets after p: next plus each one it chains to.
	depth := 1
	for cur := next; cur != nil && cur.Fallback != "" && cur.Fallback != SimpleFallback; {
		if cur.Fallback == p.ID {
			return "", fmt.Errorf("%q already falls back to %q", next.DisplayName(), p.DisplayName())
		}
		depth++
		if depth > MaxFallbacks {
			return "", fmt.Errorf("a preset can have at most %d fallbacks in a row", MaxFallbacks)
		}
		var err error
		if cur, err = s.Get(ctx, cur.Fallback); err != nil {
			break
		}
	}
	// Presets that already fall back to p gain the whole new chain too.
	if all, err := s.store.ListPresets(ctx); err == nil {
		byFallback := map[string][]string{}
		for _, o := range all {
			if o.ID != p.ID && o.Fallback != "" {
				byFallback[o.Fallback] = append(byFallback[o.Fallback], o.ID)
			}
		}
		seen := map[string]bool{p.ID: true}
		level := []string{p.ID}
		for dist := 1; len(level) > 0; dist++ {
			var nextLevel []string
			for _, id := range level {
				for _, up := range byFallback[id] {
					if seen[up] {
						continue
					}
					seen[up] = true
					if dist+depth > MaxFallbacks {
						return "", fmt.Errorf("a preset can have at most %d fallbacks in a row", MaxFallbacks)
					}
					nextLevel = append(nextLevel, up)
				}
			}
			level = nextLevel
		}
	}
	return next.ID, nil
}

func (s *Service) create(ctx context.Context, p *Preset) (*Preset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	p.ID = uuid.NewString()
	p.CreatedAt = now
	if p.Sync.Mode == "" {
		p.Sync = DefaultSyncSettings()
	}
	// Sync settings given on import: fill what is left out, refuse what is
	// invalid (a preset with an unknown schedule would never be checked).
	def := DefaultSyncSettings()
	if p.Sync.Schedule == "" {
		p.Sync.Schedule = def.Schedule
	}
	if p.Sync.NewFormats == "" {
		p.Sync.NewFormats = def.NewFormats
	}
	if p.Origin.Kind == OriginManual {
		p.Sync.Mode = SyncManual
		p.Sync.Schedule = ScheduleManual
	}
	if err := ValidateSync(p.Sync); err != nil {
		return nil, err
	}
	if err := s.save(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

// TrashCatalog lists the profiles and groups the merged sources offer.
type TrashCatalog struct {
	Commit   string                       `json:"commit"`
	Warnings []string                     `json:"warnings,omitempty"`
	Profiles map[arr.App][]CatalogProfile `json:"profiles"`
}

// CatalogProfile describes one importable TRaSH profile.
type CatalogProfile struct {
	TrashID     string   `json:"trashId"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Group       string   `json:"group,omitempty"`
	ScoreSet    string   `json:"scoreSet,omitempty"`
	ScoreSets   []string `json:"scoreSets"`
	Groups      int      `json:"groups"`
	Formats     int      `json:"formats"`
}

// Catalog returns the importable TRaSH profiles.
func (s *Service) Catalog(ctx context.Context) (*TrashCatalog, error) {
	snap, warnings, err := s.fetcher.MergedSnapshot(ctx, s.sources(), nil)
	if err != nil {
		return nil, err
	}
	if len(snap.Skipped) > 0 {
		warnings = append(warnings, fmt.Sprintf("%d TRaSH file(s) could not be read and are left out: %s", len(snap.Skipped), strings.Join(snap.Skipped, "; ")))
	}
	out := &TrashCatalog{Commit: snap.Commit, Warnings: warnings, Profiles: map[arr.App][]CatalogProfile{}}
	for _, app := range []arr.App{arr.AppSonarr, arr.AppRadarr} {
		data := snap.App(app)
		groupName := map[string]string{}
		for _, pg := range data.ProfileGroups {
			for _, id := range pg.Profiles {
				groupName[id] = pg.Name
			}
		}
		sets := map[string]bool{}
		for _, cf := range data.CustomFormats {
			for k := range cf.TrashScores {
				sets[k] = true
			}
		}
		setList := make([]string, 0, len(sets))
		for k := range sets {
			setList = append(setList, k)
		}
		sort.Strings(setList)
		for _, qp := range snap.ProfileList(app) {
			out.Profiles[app] = append(out.Profiles[app], CatalogProfile{
				TrashID: qp.TrashID, Name: qp.Name, Description: stripHTML(qp.TrashDescription), Group: groupName[qp.TrashID],
				ScoreSet: qp.TrashScoreSet, ScoreSets: setList, Groups: len(snap.GroupsFor(app, qp.TrashID)), Formats: len(qp.FormatItems),
			})
		}
	}
	return out, nil
}

func stripHTML(s string) string {
	s = strings.ReplaceAll(s, "<br>", "\n")
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == '<':
			in = true
		case r == '>':
			in = false
		case !in:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// TrashImport describes a TRaSH profile import.
type TrashImport struct {
	App            arr.App                      `json:"app"`
	ProfileTrashID string                       `json:"profileTrashId"`
	Name           string                       `json:"name,omitempty"`
	ScoreSet       string                       `json:"scoreSet,omitempty"`
	QualitySize    string                       `json:"qualitySize,omitempty"`
	Groups         map[string]trash.GroupChoice `json:"groups,omitempty"`
	Sync           *SyncSettings                `json:"sync,omitempty"`
}

// ImportTrash creates a preset from a TRaSH profile.
func (s *Service) ImportTrash(ctx context.Context, in TrashImport) (*Preset, []string, error) {
	if !in.App.Valid() {
		return nil, nil, fmt.Errorf("app must be sonarr or radarr")
	}
	snap, warnings, err := s.fetcher.MergedSnapshot(ctx, s.sources(), nil)
	if err != nil {
		return nil, nil, err
	}
	origin := Origin{Kind: OriginTrash, ProfileTrashID: in.ProfileTrashID, ScoreSet: in.ScoreSet, QualitySize: in.QualitySize}
	up, name, missing, err := trashUpstream(snap, in.App, origin, s.now())
	warnings = append(warnings, missing...)
	if err != nil {
		return nil, warnings, err
	}
	audience := AudienceForProfileName(name)
	if in.Name != "" {
		name = in.Name
	}
	p := &Preset{App: in.App, Name: name, Audience: audience, Origin: origin, Upstream: up}
	if len(in.Groups) > 0 {
		p.Overrides.Groups = in.Groups
		for id := range in.Groups {
			recordBase(p, "group:"+id, false)
		}
	}
	if in.Sync != nil {
		p.Sync = *in.Sync
	}
	created, err := s.create(ctx, p)
	return created, warnings, err
}

// ArrImport describes an import from a Sonarr/Radarr instance.
type ArrImport struct {
	URL       string        `json:"url"`
	APIKey    string        `json:"apiKey"`
	ProfileID int           `json:"profileId"`
	Name      string        `json:"name,omitempty"`
	Sync      *SyncSettings `json:"sync,omitempty"`
}

// ArrProfiles lists the quality profiles of an instance.
func (s *Service) ArrProfiles(ctx context.Context, rawURL, apiKey string) (arr.App, []arrclient.RemoteProfile, error) {
	client, err := arrclient.New(rawURL, apiKey, s.fetcher.HTTP)
	if err != nil {
		return "", nil, err
	}
	status, err := client.SystemStatus(ctx)
	if err != nil {
		return "", nil, err
	}
	app, err := status.App()
	if err != nil {
		return "", nil, err
	}
	profiles, err := client.ListQualityProfiles(ctx)
	return app, profiles, err
}
