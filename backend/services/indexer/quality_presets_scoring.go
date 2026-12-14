package indexer

import (
	"fmt"
	"log"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"novastream/config"
	"novastream/internal/arr"
	"novastream/models"
	"novastream/services/qualityprofiles"
	"novastream/utils/filter"
)

type presetScored struct {
	result models.NZBResult
	eval   arr.Evaluation
}

// comparePresetResults keeps the fixed correctness checks first, then the
// preset's own order, then mediastorm's service priority and a
// deterministic tie-break. (The explicit audio language is applied
// afterwards by prioritizeExplicitAudio, as for the simple ranking.)
func comparePresetResults(a, b presetScored, active *qualityprofiles.Active, servicePriority config.StreamingServicePriority) int {
	if c := compareCountryMatch(a.result, b.result); c != 0 {
		return c
	}
	if c := compareEpisodeYearMatch(a.result, b.result); c != 0 {
		return c
	}
	// Without a protocol of the preset's own, mediastorm's service priority
	// orders usenet and debrid (torrent) results.
	protocol := arr.ProtocolUnknown
	switch servicePriority {
	case config.StreamingServicePriorityUsenet:
		protocol = arr.ProtocolUsenet
	case config.StreamingServicePriorityDebrid:
		protocol = arr.ProtocolTorrent
	}
	if c := active.Evaluator.CompareWithProtocol(a.eval, b.eval, protocol); c != 0 {
		return c
	}
	return compareDeterministicTieBreaker(a.result, b.result)
}

func annotatePresetResult(r models.NZBResult, active *qualityprofiles.Active, ev arr.Evaluation) models.NZBResult {
	attrs := make(map[string]string, len(r.Attributes)+4)
	for k, v := range r.Attributes {
		attrs[k] = v
	}
	attrs["qualityPreset"] = active.Name
	attrs["qualityPresetId"] = active.PresetID
	attrs["arrQuality"] = ev.Release.Quality.Name
	attrs["customFormatScore"] = strconv.Itoa(ev.Score)
	names := make([]string, 0, len(ev.Formats))
	for _, f := range ev.Formats {
		names = append(names, f.Name)
	}
	if len(names) > 0 {
		attrs["customFormats"] = strings.Join(names, ", ")
	} else {
		delete(attrs, "customFormats")
	}
	r.Attributes = attrs
	return r
}

// Score breakdown criteria of preset-ranked results. The first item of every
// preset breakdown is PresetBreakdownCriterion; the quality position and
// the total custom format score are what the preset ranks by.
const (
	PresetBreakdownCriterion   = "Quality Preset"
	PresetQualityCriterion     = "Quality"
	PresetFormatScoreCriterion = "Custom Format Score"
	// PresetRevisionCriterion ranks propers and repacks between quality and
	// score when the profile prefers them (RankValue: version*100 + real).
	PresetRevisionCriterion = "Revision"
)

// presetBreakdown explains a preset evaluation in the score breakdown.
func presetBreakdown(active *qualityprofiles.Active, ev arr.Evaluation) []models.ScoreBreakdownItem {
	group := ""
	if ev.QualityGroup != "" {
		group = " in group " + ev.QualityGroup
	}
	items := []models.ScoreBreakdownItem{
		{Criterion: PresetBreakdownCriterion, Reason: fmt.Sprintf("ranked by %s preset %q (quality first, then custom format score)", active.App, active.Name)},
		{Criterion: PresetQualityCriterion, RankValue: int64(ev.QualityRank), Reason: fmt.Sprintf("%s%s (position %d)", ev.Release.Quality.Name, group, ev.QualityRank)},
	}
	if active.Evaluator.Profile().Propers == arr.PropersPreferAndUpgrade {
		rev := ev.Release.Revision
		items = append(items, models.ScoreBreakdownItem{Criterion: PresetRevisionCriterion, RankValue: int64(rev.Version*100 + rev.Real),
			Reason: fmt.Sprintf("version %d (propers and repacks preferred)", rev.Version)})
	}
	for _, f := range ev.Formats {
		items = append(items, models.ScoreBreakdownItem{Criterion: "Custom Format: " + f.Name, Points: f.Score, RankValue: int64(f.Score), Reason: "matched"})
	}
	items = append(items, models.ScoreBreakdownItem{Criterion: PresetFormatScoreCriterion, Points: ev.Score, RankValue: int64(ev.Score),
		Reason: fmt.Sprintf("%d format(s) matched; minimum %d", len(ev.Formats), active.Evaluator.Profile().MinFormatScore)})
	langs := make([]string, 0, len(ev.Release.Languages))
	for _, l := range ev.Release.Languages {
		langs = append(langs, string(l))
	}
	items = append(items, models.ScoreBreakdownItem{Criterion: "Languages", Reason: strings.Join(langs, ", ")})
	if ev.Release.ReleaseGroup != "" {
		items = append(items, models.ScoreBreakdownItem{Criterion: "Release Group", Reason: ev.Release.ReleaseGroup})
	}
	for _, r := range ev.Rejections {
		items = append(items, models.ScoreBreakdownItem{Criterion: "Rejected", Reason: r})
	}
	return items
}

func presetRejectReason(ev arr.Evaluation) string {
	return "quality preset: " + strings.Join(ev.Rejections, "; ")
}

// rankWithPreset evaluates passed results, drops the ones the preset
// rejects and sorts the rest. It returns the kept results and the
// rejected evaluations.
func (s *Service) rankWithPreset(active *qualityprofiles.Active, results []models.NZBResult, opts SearchOptions, servicePriority config.StreamingServicePriority) ([]models.NZBResult, []presetScored) {
	kept, rejected := s.evaluatePreset(active, results, opts, servicePriority)
	out := make([]models.NZBResult, len(kept))
	for i, k := range kept {
		out[i] = k.result
	}
	return out, rejected
}

func (s *Service) evaluatePreset(active *qualityprofiles.Active, results []models.NZBResult, opts SearchOptions, servicePriority config.StreamingServicePriority) ([]presetScored, []presetScored) {
	rc := presetReleaseContext(opts)
	scored := make([]presetScored, len(results))
	forEachParallel(len(results), func(i int) {
		ev := active.Evaluator.Evaluate(presetRelease(active, results[i], rc))
		scored[i] = presetScored{result: annotatePresetResult(results[i], active, ev), eval: ev}
	})
	var kept, rejected []presetScored
	for _, ps := range scored {
		if ps.eval.Allowed {
			kept = append(kept, ps)
		} else {
			rejected = append(rejected, ps)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		return comparePresetResults(kept[i], kept[j], active, servicePriority) < 0
	})
	log.Printf("[quality-preset] %q: %d of %d results wanted", active.Name, len(kept), len(results))
	return kept, rejected
}

// presetParallelMin is the result count from which evaluation is spread
// over several goroutines; parsing and custom format matching cost roughly
// half a millisecond per release.
const presetParallelMin = 32

// forEachParallel calls fn for every index in [0, n), on up to GOMAXPROCS
// goroutines when n is large enough to be worth it.
func forEachParallel(n int, fn func(i int)) {
	workers := runtime.GOMAXPROCS(0)
	if n < presetParallelMin || workers < 2 {
		for i := 0; i < n; i++ {
			fn(i)
		}
		return
	}
	if workers > n/8 {
		workers = n / 8
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				fn(i)
			}
		}()
	}
	wg.Wait()
}

// scoreWithPreset turns detailed filter output into scored results ranked
// by the preset: filter rejections and preset rejections become filtered
// results, the rest is sorted by the preset.
func (s *Service) scoreWithPreset(active *qualityprofiles.Active, detailed []filter.FilteredResult, opts SearchOptions, servicePriority config.StreamingServicePriority) (passed, filtered []models.ScoredNZBResult) {
	var candidates []models.NZBResult
	for _, fr := range detailed {
		if fr.Passed {
			candidates = append(candidates, fr.Result)
			continue
		}
		filtered = append(filtered, models.ScoredNZBResult{NZBResult: fr.Result, FilterStatus: "filtered", FilterReason: fr.RejectReason})
	}
	kept, rejected := s.evaluatePreset(active, candidates, opts, servicePriority)
	for _, k := range kept {
		sr := models.ScoredNZBResult{NZBResult: k.result, FilterStatus: "passed", TotalScore: k.eval.Score}
		if opts.IncludeScoreBreakdown {
			sr.ScoreBreakdown = presetBreakdown(active, k.eval)
		}
		passed = append(passed, sr)
	}
	for _, r := range rejected {
		sr := models.ScoredNZBResult{NZBResult: r.result, FilterStatus: "filtered", FilterReason: presetRejectReason(r.eval), TotalScore: r.eval.Score}
		if opts.IncludeScoreBreakdown {
			sr.ScoreBreakdown = presetBreakdown(active, r.eval)
		}
		filtered = append(filtered, sr)
	}
	return passed, filtered
}

// capPerResolution keeps at most max results per resolution (0 = no cap).
func capPerResolution(results []models.ScoredNZBResult, max int) []models.ScoredNZBResult {
	if max <= 0 {
		return results
	}
	counts := map[int]int{}
	limited := make([]models.ScoredNZBResult, 0, len(results))
	for _, r := range results {
		res := extractResolutionFromResult(r.NZBResult)
		if counts[res] < max {
			limited = append(limited, r)
			counts[res]++
		}
	}
	return limited
}

// presetFallbackFilters are a split search's own filters, kept for a source
// whose preset chain ends in the simple ranking.
type presetFallbackFilters struct {
	bundle effectiveFilterBundle
	titles []string
}

// withAnimeFilterOut is bundle with the anime language filter-out terms a
// search without a preset adds (copied, not shared).
func withAnimeFilterOut(bundle effectiveFilterBundle, opts SearchOptions, animeSettings models.AnimeFilteringSettings) effectiveFilterBundle {
	if !opts.IsAnime || !models.BoolVal(animeSettings.AnimeLanguageEnabled, false) {
		return bundle
	}
	langCode := "eng"
	if animeSettings.AnimePreferredLanguage != nil && *animeSettings.AnimePreferredLanguage != "" {
		langCode = *animeSettings.AnimePreferredLanguage
	}
	_, _, terms := filter.GetAnimeLanguageTerms(langCode)
	if len(terms) == 0 {
		return bundle
	}
	add := func(list []string) []string { return append(append([]string(nil), list...), terms...) }
	bundle.Default.FilterOutTerms = add(bundle.Default.FilterOutTerms)
	bundle.Debrid.FilterOutTerms = add(bundle.Debrid.FilterOutTerms)
	bundle.Usenet.FilterOutTerms = add(bundle.Usenet.FilterOutTerms)
	return bundle
}

// nonEmpty is a one-element list of s, or nil when s is blank.
func nonEmpty(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []string{s}
}

// rankPresetPassed finishes a preset ranking's passed results: the explicit
// audio language comes first (in every mode), then the per-resolution cap,
// so a release with that audio is not capped away.
func rankPresetPassed(passed []models.ScoredNZBResult, audio string, maxPerResolution int) []models.ScoredNZBResult {
	prioritizeExplicitAudioScored(passed, audio)
	return capPerResolution(passed, maxPerResolution)
}
