package qualityprofiles

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"novastream/internal/arr"
	"novastream/internal/trash"
)

// ApplyPlan accepts a plan: the current state goes to history, the merged
// upstream becomes current, new formats follow the preset's policy and
// formats that were removed upstream but customised are kept as own
// formats. Conflicts are recorded; the user's values stay in effect.
func ApplyPlan(p *Preset, plan *Plan, note string, now time.Time) {
	pushHistory(p, note, now)
	for _, r := range plan.Removed {
		if !r.Kept {
			continue
		}
		if p.Overrides.Formats == nil {
			p.Overrides.Formats = map[string]arr.CustomFormat{}
		}
		if _, ok := p.Overrides.Formats[r.Key]; !ok {
			if cf, ok := p.Upstream.Formats[r.Key]; ok {
				p.Overrides.Formats[r.Key] = copyFormat(cf)
			}
		}
		if p.Overrides.Scores == nil {
			p.Overrides.Scores = map[string]int{}
		}
		if _, ok := p.Overrides.Scores[r.Key]; !ok {
			if v, ok := upstreamScore(p.Upstream, r.Key); ok {
				p.Overrides.Scores[r.Key] = v
			}
		}
	}
	p.Removed = append(p.Removed, plan.Removed...)
	if len(p.Removed) > 50 {
		p.Removed = p.Removed[len(p.Removed)-50:]
	}
	switch p.Sync.NewFormats {
	case NewFormatsDisable:
		for _, k := range plan.NewFormats {
			if p.Overrides.Disabled == nil {
				p.Overrides.Disabled = map[string]bool{}
			}
			if _, set := p.Overrides.Disabled[k]; !set {
				p.Overrides.Disabled[k] = true
			}
		}
	case NewFormatsReview:
		seen := map[string]bool{}
		for _, k := range p.ReviewFormats {
			seen[k] = true
		}
		for _, k := range plan.NewFormats {
			if !seen[k] {
				p.ReviewFormats = append(p.ReviewFormats, k)
			}
		}
	}
	byPath := map[string]int{}
	for i, c := range p.Conflicts {
		byPath[c.Path] = i
	}
	for _, c := range plan.Conflicts {
		if i, ok := byPath[c.Path]; ok {
			p.Conflicts[i] = c
		} else {
			p.Conflicts = append(p.Conflicts, c)
		}
	}
	p.Upstream = plan.Next
	p.Pending = nil
	p.UpdatedAt = now
}

func pushHistory(p *Preset, note string, now time.Time) {
	var ov Overrides
	_ = json.Unmarshal([]byte(jsonString(p.Overrides)), &ov)
	entry := HistoryEntry{ID: fmt.Sprintf("h%d", now.UnixNano()), AppliedAt: now, Commit: p.Upstream.Commit, Note: note, Upstream: p.Upstream, Overrides: ov,
		ReviewFormats: append([]string(nil), p.ReviewFormats...)}
	p.History = append([]HistoryEntry{entry}, p.History...)
	if len(p.History) > MaxHistory {
		p.History = p.History[:MaxHistory]
	}
}

// Rollback restores a history entry. The current state is kept in history
// so the rollback itself can be undone.
func Rollback(p *Preset, historyID string, now time.Time) error {
	for _, h := range p.History {
		if h.ID != historyID {
			continue
		}
		target := h
		pushHistory(p, "before rollback to "+short(target.Commit), now)
		p.Upstream = target.Upstream
		p.Overrides = target.Overrides
		p.ReviewFormats = append([]string(nil), target.ReviewFormats...)
		p.Pending = nil
		p.Conflicts = nil
		p.UpdatedAt = now
		return nil
	}
	return fmt.Errorf("history entry %q not found", historyID)
}

func short(commit string) string {
	if i := strings.LastIndex(commit, "@"); i >= 0 {
		commit = commit[i+1:]
	}
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

// ConflictChoice resolves a reported conflict.
type ConflictChoice string

const (
	KeepYours    ConflictChoice = "yours"
	TakeUpstream ConflictChoice = "upstream"
	EditValue    ConflictChoice = "edit"
)

// ResolveConflict applies a choice to one conflict. For EditValue, value
// is the new override in the same JSON form the API uses for that field.
func ResolveConflict(p *Preset, path string, choice ConflictChoice, value json.RawMessage, now time.Time) error {
	idx := -1
	for i, c := range p.Conflicts {
		if c.Path == path {
			idx = i
		}
	}
	if idx < 0 {
		return fmt.Errorf("no conflict for %q", path)
	}
	switch choice {
	case KeepYours:
		recordBase(p, path, true)
	case TakeUpstream:
		clearOverride(p, path)
	case EditValue:
		if err := setOverride(p, path, value); err != nil {
			return err
		}
		recordBase(p, path, true)
	default:
		return fmt.Errorf("unknown choice %q", choice)
	}
	p.Conflicts = append(p.Conflicts[:idx], p.Conflicts[idx+1:]...)
	p.UpdatedAt = now
	return nil
}

// recordBase stores the current upstream value behind an override path.
// With force the stored base is replaced (acknowledging an upstream
// change); otherwise an existing base is kept.
func recordBase(p *Preset, path string, force bool) {
	if p.Overrides.Base == nil {
		p.Overrides.Base = map[string]string{}
	}
	if _, ok := p.Overrides.Base[path]; ok && !force {
		return
	}
	p.Overrides.Base[path] = upstreamValue(p.Upstream, path)
}

func clearOverride(p *Preset, path string) {
	kind, key, _ := strings.Cut(path, ":")
	ov := &p.Overrides
	switch kind {
	case "score":
		delete(ov.Scores, key)
	case "format":
		if _, upstream := p.Upstream.Formats[key]; upstream {
			delete(ov.Formats, key)
		}
	case "items":
		ov.Items = nil
	case "minFormatScore":
		ov.MinFormatScore = nil
	case "language":
		ov.Language = nil
	case "propers":
		ov.Propers = nil
	case "size":
		delete(ov.SizeLimits, key)
	case "group":
		delete(ov.Groups, key)
	}
	delete(ov.Base, path)
}

func setOverride(p *Preset, path string, value json.RawMessage) error {
	kind, key, _ := strings.Cut(path, ":")
	ov := &p.Overrides
	switch kind {
	case "score":
		var v int
		if err := json.Unmarshal(value, &v); err != nil {
			return fmt.Errorf("score must be a number: %w", err)
		}
		if ov.Scores == nil {
			ov.Scores = map[string]int{}
		}
		ov.Scores[key] = v
	case "format":
		var cf arr.CustomFormat
		if err := json.Unmarshal(value, &cf); err != nil {
			return fmt.Errorf("invalid custom format: %w", err)
		}
		if _, err := arr.Compile(p.App, cf); err != nil {
			return err
		}
		if ov.Formats == nil {
			ov.Formats = map[string]arr.CustomFormat{}
		}
		ov.Formats[key] = cf
	case "items":
		var items []arr.ProfileItem
		if err := json.Unmarshal(value, &items); err != nil {
			return err
		}
		ov.Items = items
	case "minFormatScore":
		var v int
		if err := json.Unmarshal(value, &v); err != nil {
			return err
		}
		ov.MinFormatScore = &v
	case "language":
		var v arr.Language
		if err := json.Unmarshal(value, &v); err != nil {
			return err
		}
		ov.Language = &v
	case "propers":
		var v arr.PropersMode
		if err := json.Unmarshal(value, &v); err != nil {
			return err
		}
		ov.Propers = &v
	case "size":
		var l arr.SizeLimit
		if err := json.Unmarshal(value, &l); err != nil {
			return err
		}
		if ov.SizeLimits == nil {
			ov.SizeLimits = map[string]arr.SizeLimit{}
		}
		ov.SizeLimits[key] = l
	case "group":
		var c trash.GroupChoice
		if err := json.Unmarshal(value, &c); err != nil {
			return err
		}
		if ov.Groups == nil {
			ov.Groups = map[string]trash.GroupChoice{}
		}
		ov.Groups[key] = c
	default:
		return fmt.Errorf("unknown override path %q", path)
	}
	return nil
}
