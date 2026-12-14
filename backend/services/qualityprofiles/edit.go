package qualityprofiles

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"novastream/internal/arr"
	"novastream/internal/arr/arrclient"
)

// ImportArr creates a preset from an instance's quality profile.
func (s *Service) ImportArr(ctx context.Context, in ArrImport) (*Preset, error) {
	client, err := arrclient.New(in.URL, in.APIKey, s.fetcher.HTTP)
	if err != nil {
		return nil, err
	}
	up, name, app, err := arrUpstream(ctx, client, in.ProfileID, s.now())
	if err != nil {
		return nil, err
	}
	audience := AudienceForProfileName(name)
	if in.Name != "" {
		name = in.Name
	}
	p := &Preset{App: app, Name: name, Audience: audience, Origin: Origin{Kind: OriginArr, ArrURL: client.BaseURL, ArrAPIKey: in.APIKey, ArrProfileID: in.ProfileID}, Upstream: up}
	if in.Sync != nil {
		p.Sync = *in.Sync
	}
	return s.create(ctx, p)
}

// ImportJSON creates a manual preset from pasted JSON.
func (s *Service) ImportJSON(ctx context.Context, data []byte, fallbackApp arr.App, name string) (*Preset, error) {
	up, ov, docName, app, err := parseImport(data, fallbackApp, s.now())
	if err != nil {
		return nil, err
	}
	// An exported preset says its audience; a TRaSH profile is tagged by name.
	audience := importAudience(data, docName)
	if name == "" {
		name = docName
	}
	if name == "" {
		name = "Imported preset"
	}
	return s.create(ctx, &Preset{App: app, Name: name, Audience: audience, Origin: Origin{Kind: OriginManual}, Upstream: up, Overrides: ov})
}

// heldFormatsSwitchedOff returns a copy of p's overrides in which formats
// still waiting for review are switched off. Copies and exports carry no
// review queue, and a format the user has not approved must not become
// active on the way.
func heldFormatsSwitchedOff(p *Preset) Overrides {
	data, _ := json.Marshal(p.Overrides)
	var ov Overrides
	_ = json.Unmarshal(data, &ov)
	for _, k := range p.ReviewFormats {
		if _, set := ov.Disabled[k]; set {
			continue
		}
		if ov.Disabled == nil {
			ov.Disabled = map[string]bool{}
		}
		ov.Disabled[k] = true
	}
	return ov
}

// Duplicate copies a preset (as a manual preset that no longer syncs).
func (s *Service) Duplicate(ctx context.Context, id, name string) (*Preset, error) {
	src, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	data, _ := json.Marshal(src)
	var cp Preset
	_ = json.Unmarshal(data, &cp)
	cp.Name = name
	cp.Origin = Origin{Kind: OriginManual}
	cp.Overrides = heldFormatsSwitchedOff(src)
	cp.Overrides.Name = nil
	cp.Pending, cp.Conflicts, cp.History, cp.Removed, cp.ReviewFormats = nil, nil, nil, nil, nil
	cp.LastCheckedAt, cp.LastCheckError = nil, ""
	if cp.Name == "" {
		cp.Name = src.DisplayName() + " (copy)"
	}
	return s.create(ctx, &cp)
}

// SetOverride sets one override (see setOverride for paths) and records
// the upstream value it replaces.
func (s *Service) SetOverride(ctx context.Context, id, path string, value json.RawMessage) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		if err := setOverride(p, path, value); err != nil {
			return err
		}
		recordBase(p, path, false)
		return nil
	})
}

// ClearOverride reverts one override to upstream.
func (s *Service) ClearOverride(ctx context.Context, id, path string) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		clearOverride(p, path)
		return nil
	})
}

// AddFormat adds an own custom format with a score.
func (s *Service) AddFormat(ctx context.Context, id string, cf arr.CustomFormat, score int) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		if _, err := arr.Compile(p.App, cf); err != nil {
			return err
		}
		if cf.TrashID == "" {
			cf.TrashID = "own-" + uuid.NewString()[:8]
		}
		key := cf.Key()
		if _, exists := p.Upstream.Formats[key]; exists {
			return fmt.Errorf("format %q already exists upstream; edit it instead", cf.Name)
		}
		if p.Overrides.Formats == nil {
			p.Overrides.Formats = map[string]arr.CustomFormat{}
		}
		if p.Overrides.Scores == nil {
			p.Overrides.Scores = map[string]int{}
		}
		p.Overrides.Formats[key] = cf
		p.Overrides.Scores[key] = score
		return nil
	})
}

// RemoveFormat deletes an own format, or reverts an edited upstream format.
func (s *Service) RemoveFormat(ctx context.Context, id, key string) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		if _, upstream := p.Upstream.Formats[key]; upstream {
			clearOverride(p, "format:"+key)
			return nil
		}
		delete(p.Overrides.Formats, key)
		delete(p.Overrides.Scores, key)
		delete(p.Overrides.Disabled, key)
		return nil
	})
}

// SetDisabled enables or disables a format.
func (s *Service) SetDisabled(ctx context.Context, id, key string, disabled bool) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		if p.Overrides.Disabled == nil {
			p.Overrides.Disabled = map[string]bool{}
		}
		if disabled {
			p.Overrides.Disabled[key] = true
		} else {
			delete(p.Overrides.Disabled, key)
		}
		return nil
	})
}

// UpdateSettings replaces the sync settings and plain options.
type SettingsUpdate struct {
	Name              *string          `json:"name,omitempty"`
	Sync              *SyncSettings    `json:"sync,omitempty"`
	EnforceSizeLimits *bool            `json:"enforceSizeLimits,omitempty"`
	PreferredProtocol *arr.Protocol    `json:"preferredProtocol,omitempty"`
	MultiLanguages    *[]arr.Language  `json:"multiLanguages,omitempty"`
	Propers           *arr.PropersMode `json:"propers,omitempty"`
	Audience          *Audience        `json:"audience,omitempty"`
	// Fallback is another preset of the same app, "simple" or "" (none).
	Fallback *string `json:"fallback,omitempty"`
	// Connection moves a Sonarr/Radarr preset to another URL or API key; an
	// empty API key keeps the stored one.
	Connection *ArrConnection `json:"connection,omitempty"`
}

// ArrConnection is a Sonarr/Radarr instance address.
type ArrConnection struct {
	URL    string `json:"url"`
	APIKey string `json:"apiKey"`
}

// ValidateSync checks sync settings.
func ValidateSync(s SyncSettings) error {
	switch s.Mode {
	case SyncAuto, SyncNotify, SyncManual, SyncPinned:
	default:
		return fmt.Errorf("invalid sync mode %q", s.Mode)
	}
	if s.Mode == SyncPinned && strings.TrimSpace(s.PinnedCommit) == "" {
		return fmt.Errorf("pinned mode needs a commit")
	}
	switch s.Schedule {
	case ScheduleDaily, ScheduleWeekly, ScheduleManual:
	default:
		return fmt.Errorf("invalid schedule %q", s.Schedule)
	}
	switch s.NewFormats {
	case NewFormatsEnable, NewFormatsDisable, NewFormatsReview:
	default:
		return fmt.Errorf("invalid new-format policy %q", s.NewFormats)
	}
	return nil
}

// UpdateSettings applies a settings update.
func (s *Service) UpdateSettings(ctx context.Context, id string, in SettingsUpdate) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		if in.Name != nil {
			name := strings.TrimSpace(*in.Name)
			if name == "" {
				return fmt.Errorf("name must not be empty")
			}
			p.Overrides.Name = &name
		}
		if in.Sync != nil {
			if err := ValidateSync(*in.Sync); err != nil {
				return err
			}
			if p.Origin.Kind == OriginManual && in.Sync.Mode != SyncManual {
				return fmt.Errorf("manual presets have no upstream to sync")
			}
			p.Sync = *in.Sync
		}
		if in.EnforceSizeLimits != nil {
			p.Overrides.EnforceSizeLimits = in.EnforceSizeLimits
		}
		if in.PreferredProtocol != nil {
			switch *in.PreferredProtocol {
			case arr.ProtocolUnknown, arr.ProtocolUsenet, arr.ProtocolTorrent:
			default:
				return fmt.Errorf("invalid protocol %q", *in.PreferredProtocol)
			}
			p.Overrides.PreferredProtocol = in.PreferredProtocol
		}
		if in.MultiLanguages != nil {
			p.Overrides.MultiLanguages = *in.MultiLanguages
		}
		if in.Propers != nil {
			// Like the override endpoint: remember upstream's value so a later
			// upstream change is reported as a conflict.
			recordBase(p, "propers", false)
			p.Overrides.Propers = in.Propers
		}
		if in.Audience != nil {
			if !in.Audience.Valid() {
				return fmt.Errorf("invalid audience %q", *in.Audience)
			}
			p.Audience = *in.Audience
		}
		// Re-saving the current fallback skips the depth check, so presets
		// whose chains were allowed earlier can still be edited.
		if in.Fallback != nil && strings.TrimSpace(*in.Fallback) != p.Fallback {
			fallback, err := s.validFallback(ctx, p, *in.Fallback)
			if err != nil {
				return err
			}
			p.Fallback = fallback
		}
		if in.Connection != nil {
			if p.Origin.Kind != OriginArr {
				return fmt.Errorf("only Sonarr/Radarr presets have a connection")
			}
			key := strings.TrimSpace(in.Connection.APIKey)
			client, err := arrclient.New(in.Connection.URL, firstNonEmptyKey(key, p.Origin.ArrAPIKey), nil)
			if err != nil {
				return err
			}
			if key == "" && !sameArrOrigin(client.BaseURL, p.Origin.ArrURL) {
				// The stored key is sent only to the server it was entered
				// for: a new address needs the key again.
				return fmt.Errorf("enter the API key again for a new Sonarr/Radarr address")
			}
			p.Origin.ArrURL, p.Origin.ArrAPIKey = client.BaseURL, client.APIKey
		}
		return nil
	})
}

// ReviewFormats approves (enable=true) or rejects pending new formats.
func (s *Service) ReviewNewFormats(ctx context.Context, id string, keys []string, enable bool) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		drop := map[string]bool{}
		for _, k := range keys {
			drop[k] = true
		}
		var keep []string
		for _, k := range p.ReviewFormats {
			if !drop[k] {
				keep = append(keep, k)
			}
		}
		p.ReviewFormats = keep
		if !enable {
			if p.Overrides.Disabled == nil {
				p.Overrides.Disabled = map[string]bool{}
			}
			for k := range drop {
				p.Overrides.Disabled[k] = true
			}
		}
		return nil
	})
}

// fetchUpstream gets the current source state of a preset.
func (s *Service) fetchUpstream(ctx context.Context, p *Preset) (Upstream, []string, error) {
	switch p.Origin.Kind {
	case OriginTrash:
		var commits map[string]string
		if p.Sync.Mode == SyncPinned {
			commits = ParseCommits(p.Sync.PinnedCommit, s.sources())
		}
		snap, warnings, err := s.fetcher.MergedSnapshotStrict(ctx, s.sources(), commits)
		if err != nil {
			return Upstream{}, warnings, err
		}
		up, _, missing, err := trashUpstream(snap, p.App, p.Origin, s.now())
		warnings = append(warnings, missing...)
		return up, warnings, err
	case OriginArr:
		client, err := arrclient.New(p.Origin.ArrURL, p.Origin.ArrAPIKey, s.fetcher.HTTP)
		if err != nil {
			return Upstream{}, nil, err
		}
		up, _, app, err := arrUpstream(ctx, client, p.Origin.ArrProfileID, s.now())
		if err == nil && app != p.App {
			err = fmt.Errorf("instance is %s but the preset is %s", app, p.App)
		}
		return up, nil, err
	}
	return Upstream{}, nil, fmt.Errorf("manual presets have no upstream")
}

// CheckResult reports what an update check did.
type CheckResult struct {
	Preset   *Preset  `json:"preset"`
	Plan     *Plan    `json:"plan,omitempty"`
	Applied  bool     `json:"applied"`
	Staged   bool     `json:"staged"`
	UpToDate bool     `json:"upToDate"`
	Warnings []string `json:"warnings,omitempty"`
}

// Check fetches upstream and applies or stages the update according to
// the preset's sync mode. apply=true forces applying (a "sync now").
func (s *Service) Check(ctx context.Context, id string, apply bool) (*CheckResult, error) {
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.Origin.Kind == OriginManual {
		return nil, fmt.Errorf("manual presets have no upstream to sync")
	}
	fetched, warnings, ferr := s.fetchUpstream(ctx, p)
	res := &CheckResult{Warnings: warnings}
	fetchedFor, fetchedFrom := p.Sync, p.Origin
	updated, err := s.Mutate(ctx, id, func(p *Preset) error {
		now := s.now()
		if p.Origin != fetchedFrom {
			// The connection changed while fetching: neither what was
			// fetched nor its error is about the new one.
			ferr = nil
			res.Warnings = append(res.Warnings, "the preset's source changed during the check; nothing applied")
			return nil
		}
		p.LastCheckedAt = &now
		if ferr != nil {
			p.LastCheckError = ferr.Error()
			return nil
		}
		if p.Sync.Mode != fetchedFor.Mode || p.Sync.PinnedCommit != fetchedFor.PinnedCommit {
			// Pinned or unpinned while fetching: what was fetched may be the
			// wrong version; the next check uses the new settings.
			res.Warnings = append(res.Warnings, "sync settings changed during the check; nothing applied")
			return nil
		}
		p.LastCheckError = ""
		plan := PlanUpdate(p, fetched, now)
		res.Plan = plan
		if plan.Empty() {
			// Nothing this preset uses changed: record the new commit
			// without a history entry or a pending update.
			res.UpToDate = true
			p.Pending = nil
			p.Upstream = plan.Next
			return nil
		}
		switch {
		case apply || p.Sync.Mode == SyncAuto || p.Sync.Mode == SyncPinned:
			ApplyPlan(p, plan, "before sync to "+short(plan.ToCommit), now)
			res.Applied = true
		default:
			p.Pending = &Pending{FromCommit: plan.FromCommit, ToCommit: plan.ToCommit, CheckedAt: now, Upstream: plan.Next,
				Changes: plan.Changes, Conflicts: plan.Conflicts, NewFormats: plan.NewFormats}
			res.Staged = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Preset = updated
	if ferr != nil {
		return res, ferr
	}
	return res, nil
}

// ApplyPending accepts a staged update.
func (s *Service) ApplyPending(ctx context.Context, id string) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		if p.Pending == nil {
			return fmt.Errorf("no pending update")
		}
		plan := PlanUpdate(p, p.Pending.Upstream, s.now())
		ApplyPlan(p, plan, "before approved update to "+short(plan.ToCommit), s.now())
		return nil
	})
}

// DiscardPending drops a staged update.
func (s *Service) DiscardPending(ctx context.Context, id string) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		p.Pending = nil
		return nil
	})
}

// ResolveConflict applies a conflict choice.
func (s *Service) ResolveConflict(ctx context.Context, id, path string, choice ConflictChoice, value json.RawMessage) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		return ResolveConflict(p, path, choice, value, s.now())
	})
}

// Rollback restores a history entry; pin=true also pins the preset to the
// restored commit so the next sync does not undo the rollback.
func (s *Service) Rollback(ctx context.Context, id, historyID string, pin bool) (*Preset, error) {
	return s.Mutate(ctx, id, func(p *Preset) error {
		if err := Rollback(p, historyID, s.now()); err != nil {
			return err
		}
		if pin && p.Origin.Kind != OriginManual {
			p.Sync.Mode = SyncPinned
			p.Sync.PinnedCommit = p.Upstream.Commit
		}
		return nil
	})
}
