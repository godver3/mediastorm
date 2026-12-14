package qualityprofiles

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"time"

	"novastream/internal/arr"
)

// due reports whether a preset's schedule asks for a check at now.
func due(p *Preset, now time.Time) bool {
	if p.Origin.Kind == OriginManual || p.Sync.Mode == SyncManual {
		return false
	}
	var every time.Duration
	switch p.Sync.Schedule {
	case ScheduleDaily:
		every = 24 * time.Hour
	case ScheduleWeekly:
		every = 7 * 24 * time.Hour
	default:
		return false
	}
	if p.Sync.Mode == SyncPinned && p.Upstream.Commit != "" && p.Upstream.Commit == p.Sync.PinnedCommit {
		return false
	}
	return p.LastCheckedAt == nil || now.Sub(*p.LastCheckedAt) >= every-time.Minute
}

// SyncDueResult summarizes a scheduled run.
type SyncDueResult struct {
	Checked int      `json:"checked"`
	Applied int      `json:"applied"`
	Staged  int      `json:"staged"`
	Errors  []string `json:"errors,omitempty"`
}

// SyncDue checks every preset whose schedule is due (scheduler entry
// point). force checks every syncing preset regardless of schedule.
func (s *Service) SyncDue(ctx context.Context, force bool) (*SyncDueResult, error) {
	presets, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	out := &SyncDueResult{}
	now := s.now()
	for _, p := range presets {
		if p.Origin.Kind == OriginManual {
			continue
		}
		if !force && !due(p, now) {
			continue
		}
		out.Checked++
		res, err := s.Check(ctx, p.ID, false)
		if err != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("%s: %v", p.DisplayName(), err))
			continue
		}
		if res.Applied {
			out.Applied++
		}
		if res.Staged {
			out.Staged++
		}
	}
	if len(out.Errors) > 0 {
		log.Printf("[quality-presets] sync: %d checked, %d errors: %s", out.Checked, len(out.Errors), strings.Join(out.Errors, "; "))
	}
	return out, nil
}

// Active is a compiled preset ready for search.
type Active struct {
	PresetID string
	Name     string
	App      arr.App
	Audience Audience
	// Fallback is the preset ID, "simple" or "" to rank with when this
	// preset passes nothing.
	Fallback  string
	UpdatedAt time.Time
	Resolved  *Resolved
	Evaluator *arr.Evaluator
	Errors    []string
}

// Active returns the compiled preset, cached until it changes.
func (s *Service) Active(ctx context.Context, id string) (*Active, error) {
	if v, ok := s.cache.Load(id); ok {
		return v.(*Active), nil
	}
	// A change saved while this compiles must not be overwritten by the
	// stale result: store it only if no change happened in between.
	gen := s.generation.Load()
	if v, ok := s.failed.Load(id); ok && v.(failedCompile).gen == gen {
		// Failed to compile and unchanged since: not compiled again for
		// every search.
		return nil, v.(failedCompile).err
	}
	fail := func(err error) (*Active, error) {
		if s.generation.Load() == gen {
			s.failed.Store(id, failedCompile{gen: gen, err: err})
		}
		return nil, err
	}
	// Unknown IDs are not cached: requests can name any string.
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	res, err := Resolve(p)
	if err != nil {
		return fail(err)
	}
	ev, errs := res.Evaluator()
	if ev == nil {
		return fail(fmt.Errorf("preset %q: %v", p.DisplayName(), errs))
	}
	a := &Active{PresetID: p.ID, Name: p.DisplayName(), App: p.App, Audience: p.Audience, Fallback: p.Fallback, UpdatedAt: p.UpdatedAt, Resolved: res, Evaluator: ev}
	for _, e := range errs {
		a.Errors = append(a.Errors, e.Error())
	}
	if len(a.Errors) > 0 {
		// Logged once per preset version: a left-out format (an LQ format
		// with a negative score, say) changes what passes.
		log.Printf("[quality-presets] %q ranks without %d custom format(s) that failed to compile: %s", a.Name, len(a.Errors), strings.Join(a.Errors, "; "))
	}
	if s.generation.Load() == gen {
		s.cache.Store(id, a)
		if s.generation.Load() != gen {
			// A change landed between the check and the store (changed
			// bumps the generation before it drops the cache entry).
			s.cache.CompareAndDelete(id, a)
		}
	}
	return a, nil
}

// TitleResult is the evaluation of one sample title.
type TitleResult struct {
	Title      string             `json:"title"`
	Rank       int                `json:"rank"`
	Evaluation arr.Evaluation     `json:"evaluation"`
	Formats    []arr.FormatResult `json:"conditions,omitempty"`
}

// Explain evaluates sample titles with a preset, best first.
func (s *Service) Explain(ctx context.Context, id string, titles []string, rc arr.ReleaseContext, detail bool) ([]TitleResult, error) {
	a, err := s.Active(ctx, id)
	if err != nil {
		return nil, err
	}
	return explainWith(ctx, a.Evaluator, a.App, titles, rc, detail), nil
}

// explainWith ranks sample titles; it stops early when ctx ends.
func explainWith(ctx context.Context, ev *arr.Evaluator, app arr.App, titles []string, rc arr.ReleaseContext, detail bool) []TitleResult {
	out := make([]TitleResult, 0, len(titles))
	for _, t := range titles {
		if ctx.Err() != nil {
			break
		}
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		rel := ev.Prepare(arr.Parse(app, t), rc)
		r := TitleResult{Title: t, Evaluation: ev.Evaluate(rel)}
		if detail {
			r.Formats = ev.Explain(rel)
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Evaluation, out[j].Evaluation
		if a.Allowed != b.Allowed {
			return a.Allowed
		}
		return ev.Compare(a, b) < 0
	})
	for i := range out {
		out[i].Rank = i + 1
	}
	return out
}

// DryRunResult compares rankings before and after an update.
type DryRunResult struct {
	Plan   *Plan         `json:"plan"`
	Before []TitleResult `json:"before"`
	After  []TitleResult `json:"after"`
}

// DryRun shows what the pending (or a freshly fetched) update would change
// for sample titles, without saving anything.
func (s *Service) DryRun(ctx context.Context, id string, titles []string, rc arr.ReleaseContext) (*DryRunResult, error) {
	p, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	var fetched Upstream
	if p.Pending != nil {
		fetched = p.Pending.Upstream
	} else {
		fetched, _, err = s.fetchUpstream(ctx, p)
		if err != nil {
			return nil, err
		}
	}
	plan := PlanUpdate(p, fetched, s.now())
	before, err := Resolve(p)
	if err != nil {
		return nil, err
	}
	data, _ := json.Marshal(p)
	var next Preset
	_ = json.Unmarshal(data, &next)
	ApplyPlan(&next, plan, "dry run", s.now())
	after, err := Resolve(&next)
	if err != nil {
		return nil, err
	}
	evBefore, _ := before.Evaluator()
	evAfter, _ := after.Evaluator()
	return &DryRunResult{Plan: plan, Before: explainWith(ctx, evBefore, p.App, titles, rc, false), After: explainWith(ctx, evAfter, p.App, titles, rc, false)}, nil
}

func firstNonEmptyKey(keys ...string) string {
	for _, k := range keys {
		if k != "" {
			return k
		}
	}
	return ""
}

// sameArrOrigin reports whether two Sonarr/Radarr base URLs name the same
// server (scheme, host and port).
func sameArrOrigin(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Hostname(), ub.Hostname()) && port(ua) == port(ub)
}

// failedCompile remembers a preset that did not compile, until the next
// change (generation).
type failedCompile struct {
	gen uint64
	err error
}
