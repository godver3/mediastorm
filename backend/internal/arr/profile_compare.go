package arr

import (
	"cmp"
	"math"
	"sort"
	"time"
)

// CompareWithProtocol is Compare preferring protocol when the profile names
// none. Releases of different protocols are always ordered by protocol
// (usenet first when neither names one, as *arr's default delay profile):
// they rank by seeders or by age within a protocol only, so comparing
// across protocols by size would not be transitive.
func (e *Evaluator) CompareWithProtocol(a, b Evaluation, protocol Protocol) int {
	// Quality position in the profile (groups rank equally).
	if c := cmp.Compare(b.QualityRank, a.QualityRank); c != 0 {
		return c
	}
	if e.profile.Propers == PropersPreferAndUpgrade {
		if c := b.Release.Revision.Compare(a.Release.Revision); c != 0 {
			return c
		}
	}
	if c := cmp.Compare(b.Score, a.Score); c != 0 {
		return c
	}
	p := e.profile.PreferredProtocol
	if p == ProtocolUnknown {
		p = protocol
	}
	if p == ProtocolUnknown {
		p = ProtocolUsenet
	}
	if ap, bp := a.Release.Protocol == p, b.Release.Protocol == p; ap != bp {
		if ap {
			return -1
		}
		return 1
	}
	if e.profile.App == AppSonarr {
		if a.Release.FullSeason != b.Release.FullSeason {
			if a.Release.FullSeason {
				return -1
			}
			return 1
		}
		ac, bc := a.Release.EpisodeCount, b.Release.EpisodeCount
		if ac != bc && ac > 0 && bc > 0 {
			// Anime prefers more episodes per release, everything else fewer.
			if a.Release.IsAnime && b.Release.IsAnime {
				return cmp.Compare(bc, ac)
			}
			return cmp.Compare(ac, bc)
		}
	}
	if a.Release.Protocol == ProtocolTorrent && b.Release.Protocol == ProtocolTorrent {
		if c := cmpFloat(logBucket(b.Release.Seeders), logBucket(a.Release.Seeders)); c != 0 {
			return c
		}
		if c := cmpFloat(logBucket(b.Release.Peers), logBucket(a.Release.Peers)); c != 0 {
			return c
		}
	}
	if a.Release.Protocol == ProtocolUsenet && b.Release.Protocol == ProtocolUsenet {
		if c := cmpFloat(ageBucket(e.profile.App, b.Release.PublishDate), ageBucket(e.profile.App, a.Release.PublishDate)); c != 0 {
			return c
		}
	}
	return cmp.Compare(e.sizeRankValue(b.Release), e.sizeRankValue(a.Release))
}

const sizeRound = 200 * 1024 * 1024

// roundTo truncates toward zero, like *arr's Fluent.Round.
func roundTo(v, step int64) int64 {
	return v / step * step
}

// sizeRankValue is larger for better sizes: closest to the preferred size
// when one is defined and the runtime is known, otherwise the largest. As in
// *arr's comparer the preferred size is for the title's (episode) runtime,
// not scaled by episode count (the size limits are).
func (e *Evaluator) sizeRankValue(r Release) int64 {
	limit, ok := e.sizeLimit(r.Quality)
	runtime := r.RuntimeMinutes
	if ok && limit.Preferred != nil && runtime > 0 {
		preferred := int64(*limit.Preferred * float64(runtime) * 1024 * 1024)
		diff := r.Size - preferred
		if diff < 0 {
			diff = -diff
		}
		return -roundTo(diff, sizeRound)
	}
	return roundTo(r.Size, sizeRound)
}

func logBucket(v *int) float64 {
	if v == nil || *v <= 0 {
		return 0
	}
	return math.Round(math.Log10(float64(*v)))
}

// ageBucket rewards fresh usenet posts like *arr: <1h, <=24h, <=7d, then
// (Radarr only; Sonarr ranks older posts alike) by order of magnitude of
// days.
func ageBucket(app App, published time.Time) float64 {
	if published.IsZero() {
		return math.Inf(-1)
	}
	age := time.Since(published)
	switch {
	case age < time.Hour:
		return 1000
	case age <= 24*time.Hour:
		return 100
	case age <= 7*24*time.Hour:
		return 10
	}
	// *arr's Age is in whole days (TimeSpan.Days).
	days := math.Floor(age.Hours() / 24)
	if days <= 7 {
		return 10
	}
	if app == AppSonarr {
		return 1
	}
	return -math.Round(math.Log10(days))
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// SortEvaluations orders evaluations best first: allowed releases before
// rejected ones (like *arr's decision prioritization), each by Compare; tie
// keeps the input order.
func (e *Evaluator) SortEvaluations(evals []Evaluation) {
	sort.SliceStable(evals, func(i, j int) bool {
		if evals[i].Allowed != evals[j].Allowed {
			return evals[i].Allowed
		}
		return e.Compare(evals[i], evals[j]) < 0
	})
}
