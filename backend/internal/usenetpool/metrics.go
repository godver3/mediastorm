package usenetpool

import "time"

// ProviderMetricsSnapshot is one provider's counters.
type ProviderMetricsSnapshot struct {
	Host               string `json:"host"`
	ArticlesDownloaded int64  `json:"articles_downloaded"`
	ArticlesMissing    int64  `json:"articles_missing"`
	BytesDownloaded    int64  `json:"bytes_downloaded"`
	TotalErrors        int64  `json:"total_errors"`
	// State is "active", "degraded" (its last request failed and none
	// succeeded since) or "offline" (it did not answer its ping and has not
	// delivered anything since, or it is out of rotation after
	// failures).
	State string `json:"state"`
	// ActiveConnections are connections busy with a request.
	ActiveConnections int `json:"active_connections"`
	MaxConnections    int `json:"max_connections"`
	// OpenConnections are connections v5 has open, busy or idle.
	OpenConnections int `json:"open_connections"`
}

// PoolMetricsSnapshot is a point-in-time view of the pool's counters.
type PoolMetricsSnapshot struct {
	ArticlesDownloaded int64 `json:"articles_downloaded"`
	BytesDownloaded    int64 `json:"bytes_downloaded"`
	TotalErrors        int64 `json:"total_errors"`
	// ProviderMetrics by provider ID (host, or host+user).
	ProviderMetrics map[string]ProviderMetricsSnapshot `json:"provider_metrics"`
	Timestamp       time.Time                          `json:"timestamp"`
}

const (
	stateActive   = "active"
	stateDegraded = "degraded"
	stateOffline  = "offline"
)

// GetMetricsSnapshot implements Pool.
func (p *pool) GetMetricsSnapshot() PoolMetricsSnapshot {
	snap := PoolMetricsSnapshot{
		ProviderMetrics: make(map[string]ProviderMetricsSnapshot, len(p.providers)),
		Timestamp:       time.Now(),
	}
	p.mu.Lock()
	busy := make([]int, len(p.providers))
	down := make([]bool, len(p.providers))
	now := nowFunc()
	for i, pr := range p.providers {
		busy[i] = pr.inUse
		down[i] = pr.downUntil.After(now)
	}
	p.mu.Unlock()

	for i, pr := range p.providers {
		m := ProviderMetricsSnapshot{
			Host:               pr.id,
			ArticlesDownloaded: pr.articles.Load(),
			ArticlesMissing:    pr.missing.Load(),
			BytesDownloaded:    pr.bytes.Load(),
			TotalErrors:        pr.errors.Load(),
			State:              stateActive,
			ActiveConnections:  busy[i],
			MaxConnections:     pr.slots,
		}
		lastOK, lastFail := pr.lastOK.Load(), pr.lastFail.Load()
		if lastFail > lastOK {
			m.State = stateDegraded
		}
		if pr.client != nil {
			for _, ps := range pr.client.Stats().Providers {
				m.OpenConnections += ps.ActiveConnections
				if ps.Ping.Err != nil && lastOK == 0 {
					m.State = stateOffline
				}
			}
		}
		if down[i] {
			m.State = stateOffline
		}
		snap.ArticlesDownloaded += m.ArticlesDownloaded
		snap.BytesDownloaded += m.BytesDownloaded
		snap.TotalErrors += m.TotalErrors
		snap.ProviderMetrics[pr.id] = m
	}
	return snap
}
