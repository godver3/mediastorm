package config

import (
	"strings"
	"sync"
	"time"

	"novastream/internal/usenet"
	"novastream/internal/usenetpool"
)

// AltMountConfig represents the subset of configuration needed by altmount packages
type AltMountConfig struct {
	RClone    RCloneConfig
	Streaming StreamingConfig
	Import    ImportConfig
	SABnzbd   SABnzbdConfig
	WebDAV    WebDAVConfig
}

// RCloneConfig represents rclone configuration (minimal for our use)
type RCloneConfig struct {
	Password string
	Salt     string
}

// StreamingConfig represents streaming configuration
type StreamingConfig struct {
	MaxDownloadWorkers int
	MaxCacheSizeMB     int
	Connections        int // of all enabled providers
	// UsenetPool holds how playback deals with missing articles.
	UsenetPool UsenetPoolSettings
}

// ImportConfig represents import/queue processing configuration
type ImportConfig struct {
	QueueProcessingIntervalSeconds int
	RarMaxWorkers                  int
	RarMaxCacheSizeMB              int
	RarEnableMemoryPreload         bool
	RarMaxMemoryGB                 int
	VerifyPar2Completeness         bool
	// UsenetMaxConcurrentFileParsers bounds parallel yEnc header fetches per
	// title. UsenetParserShareDivisor spreads them across 1/N of the pool's free
	// connections; 0 or 1 disables the sharing heuristic.
	UsenetMaxConcurrentFileParsers int
	UsenetParserShareDivisor       int
}

// SABnzbdConfig represents SABnzbd fallback configuration
type SABnzbdConfig struct {
	Enabled        *bool
	FallbackHost   string
	FallbackAPIKey string
}

// WebDAVConfig represents WebDAV configuration
type WebDAVConfig struct {
	Prefix   string
	User     string
	Password string
}

// ConfigGetter is a function that returns the current configuration
type ConfigGetter func() *AltMountConfig

// ConfigAdapter adapts NovaStream's Settings to altmount's ConfigGetter interface
type ConfigAdapter struct {
	manager *Manager
	mu      sync.RWMutex
}

// NewConfigAdapter creates a new config adapter
func NewConfigAdapter(manager *Manager) *ConfigAdapter {
	return &ConfigAdapter{
		manager: manager,
	}
}

// GetConfig returns the current configuration in altmount format
func (ca *ConfigAdapter) GetConfig() *AltMountConfig {
	ca.mu.RLock()
	defer ca.mu.RUnlock()

	settings, err := ca.manager.Load()
	if err != nil {
		// Return defaults on error
		return &AltMountConfig{
			Streaming: StreamingConfig{
				MaxDownloadWorkers: 15,
				MaxCacheSizeMB:     100,
			},
			Import: ImportConfig{
				QueueProcessingIntervalSeconds: 1,
				RarMaxWorkers:                  40,
				RarMaxCacheSizeMB:              128,
				RarEnableMemoryPreload:         false,
				RarMaxMemoryGB:                 8,
				UsenetMaxConcurrentFileParsers: 16,
				UsenetParserShareDivisor:       4,
			},
		}
	}

	// Dynamically cap download workers based on provider connection limits
	// and the number of active usenet readers (concurrent streams).
	// Each stream gets an equal share of available connections minus headroom.
	maxWorkers := settings.Streaming.MaxDownloadWorkers
	totalConns := 0
	for _, u := range settings.Usenet {
		if u.Enabled && u.Host != "" {
			totalConns += u.Connections
		}
	}
	if totalConns > 0 {
		const headroom = 2 // reserve for STAT commands / health checks
		readers := int(usenet.ActiveReaders())
		if readers < 1 {
			readers = 1
		}
		perStreamCap := (totalConns - headroom) / readers
		if perStreamCap < 4 {
			perStreamCap = 4 // floor: at least 4 workers per stream
		}
		if maxWorkers > perStreamCap {
			maxWorkers = perStreamCap
		}
	}

	return &AltMountConfig{
		RClone: RCloneConfig{
			Password: "", // Not used in NovaStream
			Salt:     "", // Not used in NovaStream
		},
		Streaming: StreamingConfig{
			MaxDownloadWorkers: maxWorkers,
			Connections:        totalConns,
			MaxCacheSizeMB:     settings.Streaming.MaxCacheSizeMB,
			UsenetPool:         settings.UsenetPool.Normalized(),
		},
		Import: ImportConfig{
			QueueProcessingIntervalSeconds: settings.Import.QueueProcessingIntervalSeconds,
			RarMaxWorkers:                  settings.Import.RarMaxWorkers,
			RarMaxCacheSizeMB:              settings.Import.RarMaxCacheSizeMB,
			RarEnableMemoryPreload:         settings.Import.RarEnableMemoryPreload,
			RarMaxMemoryGB:                 settings.Import.RarMaxMemoryGB,
			VerifyPar2Completeness:         settings.Import.VerifyPar2Completeness,
			UsenetMaxConcurrentFileParsers: settings.Import.UsenetMaxConcurrentFileParsers,
			UsenetParserShareDivisor:       settings.Import.UsenetParserShareDivisor,
		},
		SABnzbd: SABnzbdConfig{
			Enabled:        settings.SABnzbd.Enabled,
			FallbackHost:   settings.SABnzbd.FallbackHost,
			FallbackAPIKey: settings.SABnzbd.FallbackAPIKey,
		},
		WebDAV: WebDAVConfig{
			Prefix:   settings.WebDAV.Prefix,
			User:     settings.WebDAV.Username,
			Password: settings.WebDAV.Password,
		},
	}
}

// GetConfigGetter returns a ConfigGetter function
func (ca *ConfigAdapter) GetConfigGetter() ConfigGetter {
	return ca.GetConfig
}

// idleConnectionTimeout closes sockets unused this long, so connections are
// freed promptly after playback stops, leaving headroom for new streams
// without hitting provider connection limits.
const idleConnectionTimeout = 10 * time.Second

// ToNNTPProviders converts NovaStream usenet settings to NNTP provider configs
func ToNNTPProviders(settings []UsenetSettings) []usenetpool.ProviderConfig {
	providers := make([]usenetpool.ProviderConfig, 0, len(settings))

	for _, s := range settings {
		// Skip disabled providers or those without a host
		if !s.Enabled || strings.TrimSpace(s.Host) == "" {
			continue
		}

		providers = append(providers, usenetpool.ProviderConfig{
			Host:             s.Host,
			Port:             s.Port,
			Username:         s.Username,
			Password:         s.Password,
			MaxConnections:   s.Connections,
			TLS:              s.SSL,
			IdleTimeout:      idleConnectionTimeout,
			IsBackupProvider: s.Backup,
		})
	}

	// The pool only asks backups after a primary misses, so with no primary
	// at all every request would fail: treat them all as primaries then.
	hasPrimary := false
	for _, p := range providers {
		if !p.IsBackupProvider {
			hasPrimary = true
			break
		}
	}
	if !hasPrimary {
		for i := range providers {
			providers[i].IsBackupProvider = false
		}
	}

	return providers
}
