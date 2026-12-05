package playback

import "strings"

// Prequeues that keep to the video a client plays without transcoding
// (Avoid Video Transcoding, or video transcoding disabled) carry the
// restriction in their settings scope, so a stream picked for another
// client is not handed to them. The markers are followed by the codecs.
const (
	// CopyVideoScopeMarker: candidates with other video are skipped.
	CopyVideoScopeMarker = "|copyvideo:"
	// PreferVideoScopeMarker: candidates with other video are put back.
	PreferVideoScopeMarker = "|prefervideo:"
)

// WithoutCopyVideoScope returns scope without its copy-video restriction,
// the scope the same profile and client have without it (e.g. for the
// prewarm service, which renews entries per profile and client).
func WithoutCopyVideoScope(scope string) string {
	for _, marker := range []string{CopyVideoScopeMarker, PreferVideoScopeMarker} {
		i := strings.Index(scope, marker)
		if i < 0 {
			continue
		}
		rest := scope[i+len(marker):]
		if j := strings.Index(rest, "|"); j >= 0 {
			return scope[:i] + rest[j:]
		}
		return scope[:i]
	}
	return scope
}
