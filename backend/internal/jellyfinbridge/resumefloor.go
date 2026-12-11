package jellyfinbridge

import "novastream/services/history"

// belowResumeFloor reports whether progress is too early to resume from
// (mediastorm's own floor: two minutes or five percent): such items
// start from the beginning and stay out of the resume row, as in
// mediastorm's clients.
func belowResumeFloor(position, percent float64) bool {
	return !history.MeetsResumeFloor(position, percent)
}
