package recordings

import (
	"novastream/models"
	"sort"
	"strconv"
	"strings"
	"time"
)

// retentionItem is a recording with a file, as a pass sees it.
type retentionItem struct {
	rec    models.Recording
	size   int64 // of its file now; 0 when it is missing
	active bool  // being recorded
	// undeletable: its file may not be deleted (outside the recordings
	// directory, or not a regular file); it still takes space.
	undeletable bool
}

type retentionInput struct {
	now   time.Time
	items []retentionItem
	// defaultKeep is what the keep "default" stands for (the server's).
	defaultKeep  models.RecordingKeep
	maxBytes     int64
	minFreeBytes int64
	freeBytes    int64
	freeKnown    bool
	maxDeletions int
}

type retentionDecision struct {
	rec models.Recording
	// keep is the recording's keep as the pass resolved it.
	keep   models.RecordingKeep
	size   int64
	reason string
}

// retentionPlan is what a pass may delete, in order: recordings whose keep
// lets them go (oldest first), then, while the storage limits miss need
// bytes, recordings whose keep lets go for space (watched before unwatched,
// then the oldest).
type retentionPlan struct {
	expired  []retentionDecision
	forSpace []retentionDecision
	need     int64
	max      int
}

func makeRetentionPlan(in retentionInput) retentionPlan {
	plan := retentionPlan{max: in.maxDeletions}
	if plan.max <= 0 {
		plan.max = retentionMaxDeletions
	}
	groups := completedByKeepGroup(in.items)
	var used int64
	for _, it := range in.items {
		used += it.size
		if !retentionEligible(it, in.now) {
			continue
		}
		keep := it.rec.Keep.Resolve(in.defaultKeep)
		if reason, ok := retentionExpired(it.rec, keep, groups, in.now); ok {
			plan.expired = append(plan.expired, retentionDecision{rec: it.rec, keep: keep, size: it.size, reason: reason})
			continue
		}
		if evictableForSpace(it.rec, keep) && it.size > 0 {
			plan.forSpace = append(plan.forSpace, retentionDecision{rec: it.rec, keep: keep, size: it.size, reason: "space needed"})
		}
	}
	sort.SliceStable(plan.expired, func(i, j int) bool { return olderRecording(plan.expired[i].rec, plan.expired[j].rec) })
	sort.SliceStable(plan.forSpace, func(i, j int) bool {
		a, b := plan.forSpace[i].rec, plan.forSpace[j].rec
		if (a.WatchedAt != nil) != (b.WatchedAt != nil) {
			return a.WatchedAt != nil
		}
		return olderRecording(a, b)
	})
	if in.maxBytes > 0 && used > in.maxBytes {
		plan.need = used - in.maxBytes
	}
	if in.freeKnown && in.minFreeBytes > 0 && in.freeBytes < in.minFreeBytes {
		plan.need = max64(plan.need, in.minFreeBytes-in.freeBytes)
	}
	return plan
}

// carryOut deletes what the plan allows with del, which reports whether it
// deleted the recording. Only deletions that happened count, against the
// space needed and against the pass's limit: a recording that cannot be
// deleted does not hold up the ones after it. It returns the deletions and
// the bytes the limits still miss.
func (plan retentionPlan) carryOut(del func(retentionDecision) bool) ([]retentionDecision, int64) {
	need := plan.need
	var done []retentionDecision
	for _, d := range plan.expired {
		if len(done) >= plan.max {
			break
		}
		if del(d) {
			done = append(done, d)
			need -= d.size
		}
	}
	for _, d := range plan.forSpace {
		if need <= 0 || len(done) >= plan.max {
			break
		}
		if del(d) {
			done = append(done, d)
			need -= d.size
		}
	}
	return done, max64(0, need)
}

// planRetention is what a pass deletes when every deletion succeeds, and
// the bytes the limits still miss after that.
func planRetention(in retentionInput) ([]retentionDecision, int64) {
	return makeRetentionPlan(in).carryOut(func(retentionDecision) bool { return true })
}

// completedByKeepGroup lists each keep group's completed, unprotected
// recordings newest first: what "keep latest N" counts.
func completedByKeepGroup(items []retentionItem) map[string][]models.Recording {
	groups := map[string][]models.Recording{}
	for _, it := range items {
		rec := it.rec
		if rec.Protected || rec.Status != models.RecordingStatusCompleted || strings.TrimSpace(rec.OutputPath) == "" {
			continue
		}
		key := keepGroupKey(rec)
		groups[key] = append(groups[key], rec)
	}
	for _, list := range groups {
		sort.SliceStable(list, func(i, j int) bool {
			if !list[i].StartAt.Equal(list[j].StartAt) {
				return list[i].StartAt.After(list[j].StartAt)
			}
			return list[i].ID > list[j].ID
		})
	}
	return groups
}

func keepGroupKey(rec models.Recording) string {
	if group := strings.TrimSpace(rec.KeepGroup); group != "" {
		return "group:" + group
	}
	return "recording:" + rec.ID
}

// retentionEligible: a finished recording with a file, not being recorded,
// not protected, settled after its padded end and not played recently.
func retentionEligible(it retentionItem, now time.Time) bool {
	rec := it.rec
	if it.active || it.undeletable || rec.Protected || strings.TrimSpace(rec.OutputPath) == "" {
		return false
	}
	switch rec.Status {
	case models.RecordingStatusCompleted:
	case models.RecordingStatusFailed, models.RecordingStatusCancelled:
		// A partial recording: only with something recorded.
		if rec.OutputSizeBytes <= 0 && it.size <= 0 {
			return false
		}
	default:
		return false
	}
	settled := rec.EndAt.Add(time.Duration(rec.PaddingAfterSeconds)*time.Second + retentionSettle)
	if !settled.Before(now) {
		return false
	}
	if rec.ActualEndAt != nil && !rec.ActualEndAt.Add(retentionSettle).Before(now) {
		return false
	}
	if rec.LastPlayedAt != nil && now.Sub(*rec.LastPlayedAt) <= retentionPlayedGrace {
		return false
	}
	return true
}

// retentionExpired reports whether an eligible recording's keep (resolved:
// never "default") lets it go, and why.
func retentionExpired(rec models.Recording, keep models.RecordingKeep, groups map[string][]models.Recording, now time.Time) (string, bool) {
	switch keep.Mode {
	case models.RecordingKeepLatest:
		if keep.N <= 0 {
			return "", false
		}
		kept := groups[keepGroupKey(rec)]
		if rec.Status == models.RecordingStatusCompleted {
			for i, other := range kept {
				if other.ID == rec.ID {
					if i >= keep.N {
						return "keep latest " + strconv.Itoa(keep.N), true
					}
					return "", false
				}
			}
			return "", false
		}
		// A partial recording does not count; it goes once it is older than
		// the oldest of the N kept.
		if len(kept) >= keep.N && rec.StartAt.Before(kept[keep.N-1].StartAt) {
			return "partial, older than the latest " + strconv.Itoa(keep.N), true
		}
	case models.RecordingKeepDays:
		if keep.N > 0 && now.Sub(recordingEnd(rec)) > time.Duration(keep.N)*24*time.Hour {
			return "keep " + strconv.Itoa(keep.N) + " days", true
		}
	case models.RecordingKeepWatched:
		if rec.WatchedAt == nil {
			return "", false
		}
		last := *rec.WatchedAt
		if rec.LastPlayedAt != nil && rec.LastPlayedAt.After(last) {
			last = *rec.LastPlayedAt
		}
		if now.Sub(last) > retentionWatchedGrace {
			return "watched", true
		}
	}
	return "", false
}

// evictableForSpace: the keeps (resolved) that let a recording go when space
// is needed.
func evictableForSpace(rec models.Recording, keep models.RecordingKeep) bool {
	switch keep.Mode {
	case models.RecordingKeepSpace:
		return true
	case models.RecordingKeepWatched:
		return rec.WatchedAt != nil
	}
	return false
}

func recordingEnd(rec models.Recording) time.Time {
	if rec.ActualEndAt != nil {
		return *rec.ActualEndAt
	}
	return rec.EndAt
}

func olderRecording(a, b models.Recording) bool {
	if ea, eb := recordingEnd(a), recordingEnd(b); !ea.Equal(eb) {
		return ea.Before(eb)
	}
	return a.ID < b.ID
}
