package jellyfinbridge

import (
	"encoding/json"
	"math"
	"novastream/models"
	"strconv"
	"strings"
)

// ruleKeep is the keep that applies to a rule: the server's default keep
// resolved for a rule set to it (the API reports it as effectiveKeep).
func ruleKeep(rule models.RecordingRule) models.RecordingKeep {
	if rule.EffectiveKeep != nil {
		return rule.EffectiveKeep.Effective()
	}
	return rule.Keep.RuleKeep().Resolve(models.RecordingKeep{Mode: models.RecordingKeepAll})
}

// recordingKeep is the keep that applies to a recording (see ruleKeep).
func recordingKeep(rec models.Recording) models.RecordingKeep {
	if rec.EffectiveKeep != nil {
		return rec.EffectiveKeep.Effective()
	}
	return rec.Keep.Resolve(models.RecordingKeep{Mode: models.RecordingKeepAll})
}

// keepUntil is Jellyfin's KeepUntil for a keep rule. Jellyfin has no "for N
// days" or "latest N" (the latter is KeepUpTo), so days reads as UntilDate
// and latest as UntilDeleted.
func keepUntil(k models.RecordingKeep) string {
	switch k.Effective().Mode {
	case models.RecordingKeepSpace:
		return "UntilSpaceNeeded"
	case models.RecordingKeepWatched:
		return "UntilWatched"
	case models.RecordingKeepDays:
		return "UntilDate"
	}
	return "UntilDeleted"
}

// keepUpTo is Jellyfin's KeepUpTo for a keep rule: N for "the latest N",
// otherwise 0 (keep all).
func keepUpTo(k models.RecordingKeep) int {
	if k.Effective().Mode == models.RecordingKeepLatest {
		return k.N
	}
	return 0
}

// keepFromKeepUpTo is the keep rule a client's KeepUpTo asks for: the
// latest N (at most the server's limit), or all for 0.
func keepFromKeepUpTo(n int) models.RecordingKeep {
	if n <= 0 {
		return models.RecordingKeep{Mode: models.RecordingKeepAll}
	}
	return models.RecordingKeep{Mode: models.RecordingKeepLatest, N: min(n, models.MaxRecordingKeepN)}
}

// lenientInt decodes a number or a numeric string (jellyfin-web's series
// timer editor posts KeepUpTo as a string); null or anything else leaves it
// unset rather than failing the request.
type lenientInt struct {
	set   bool
	value int
}

func (l *lenientInt) UnmarshalJSON(b []byte) error {
	*l = lenientInt{}
	if strings.TrimSpace(string(b)) == "null" {
		return nil
	}
	var f float64
	if err := json.Unmarshal(b, &f); err == nil {
		if !math.IsNaN(f) && f >= math.MinInt32 && f <= math.MaxInt32 {
			*l = lenientInt{set: true, value: int(f)}
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			*l = lenientInt{set: true, value: n}
		}
	}
	return nil
}
