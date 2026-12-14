package handlers

import (
	"strings"
)

// GetLiveUsage returns concurrent live stream usage for the requested provider.
func (m *HLSManager) GetLiveUsage(provider, bucketKey string, maxStreams int) LiveUsageSummary {
	targetProvider := normalizeLiveProvider(provider)
	targetBucket := strings.TrimSpace(bucketKey)

	m.mu.RLock()
	defer m.mu.RUnlock()
	current := 0
	// Sessions on the same channel share one provider connection, so they use one slot.
	countedUpstreams := make(map[string]bool)
	for _, session := range m.sessions {
		session.mu.RLock()
		isCounted := session.IsLive && !session.Completed
		sessionProvider := normalizeLiveProvider(session.LiveProvider)
		sessionBucket := strings.TrimSpace(session.LiveBucket)
		upstreamKey := session.LiveUpstreamKey
		session.mu.RUnlock()

		if !isCounted {
			continue
		}
		if sessionProvider != targetProvider {
			continue
		}
		if targetBucket != "" && sessionBucket != targetBucket {
			continue
		}
		if upstreamKey != "" {
			if countedUpstreams[upstreamKey] {
				continue
			}
			countedUpstreams[upstreamKey] = true
		}
		current++
	}
	atLimit := maxStreams > 0 && current >= maxStreams
	available := 0
	if maxStreams > 0 {
		available = maxStreams - current
		if available < 0 {
			available = 0
		}
	}

	return LiveUsageSummary{
		Provider:         targetProvider,
		CurrentStreams:   current,
		MaxStreams:       maxStreams,
		AvailableStreams: available,
		AtLimit:          atLimit,
		Providers: []LiveProviderUsageEntry{
			{
				Provider:  targetProvider,
				Current:   current,
				Max:       maxStreams,
				Available: available,
				AtLimit:   atLimit,
			},
		},
	}
}
