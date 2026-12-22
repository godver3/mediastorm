package handlers

import (
	"novastream/models"
	"novastream/services/badstreams"
)

// damagedCandidateBucket is where the preference buckets of damaged releases start,
// behind those of every other release from any source.
const damagedCandidateBucket = 1 << 20

// demoteDamagedResults moves releases that played past missing articles before
// behind the other results that passed the filters, and returns how many there are.
// They stay candidates: one may be the only release of a title. Filtered results keep
// their places.
func demoteDamagedResults(scored []models.ScoredNZBResult, badStreams *badstreams.Service) int {
	if badStreams == nil {
		return 0
	}
	var places []int
	var healthy, damaged []models.ScoredNZBResult
	for i, result := range scored {
		if result.FilterStatus == "filtered" {
			continue
		}
		places = append(places, i)
		if badStreams.IsDamaged(result.NZBResult) {
			damaged = append(damaged, result)
		} else {
			healthy = append(healthy, result)
		}
	}
	if len(damaged) > 0 {
		for i, result := range append(healthy, damaged...) {
			scored[places[i]] = result
		}
	}
	return len(damaged)
}

// demoteDamagedCandidates is demoteDamagedResults for unscored candidates.
func demoteDamagedCandidates(results []models.NZBResult, badStreams *badstreams.Service) []models.NZBResult {
	if badStreams == nil {
		return results
	}
	healthy := make([]models.NZBResult, 0, len(results))
	var damaged []models.NZBResult
	for _, result := range results {
		if badStreams.IsDamaged(result) {
			damaged = append(damaged, result)
		} else {
			healthy = append(healthy, result)
		}
	}
	return append(healthy, damaged...)
}

// preferenceBucketsWithDamaged is prequeuePreferenceBuckets for results whose last
// `damaged` ones are damaged releases, which get buckets of their own at the end.
// count is the number of buckets.
func preferenceBucketsWithDamaged(scored []models.ScoredNZBResult, damaged int) (buckets []int, criterion string, count int) {
	split := len(scored) - damaged
	buckets, criterion = prequeuePreferenceBuckets(scored[:split])
	count = prequeueBucketCount(buckets)
	last, lastCriterion := prequeuePreferenceBuckets(scored[split:])
	count += prequeueBucketCount(last)
	for _, bucket := range last {
		buckets = append(buckets, damagedCandidateBucket+bucket)
	}
	if criterion == "" {
		criterion = lastCriterion
	}
	return buckets, criterion, count
}
