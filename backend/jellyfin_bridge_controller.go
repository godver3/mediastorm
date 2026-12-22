package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"novastream/config"
	"novastream/handlers"
	"novastream/internal/jellyfinbridge"
	"novastream/internal/plexbridge"
	"novastream/internal/pool"
	"novastream/models"
	client_settings "novastream/services/client_settings"
	"novastream/services/landiscovery"
	"novastream/services/recordings"
	"novastream/services/remoteaccess"
	user_settings "novastream/services/user_settings"
	"novastream/services/watchrooms"
)

// publishLANDiscoveryServerID adds the remote-access identity to the mDNS TXT
// record once the Iroh host has started (it may start after the listener).
func publishLANDiscoveryServerID(advertiser *landiscovery.Advertiser, service *remoteaccess.Service, done <-chan struct{}) {
	publish := func() {
		if id, err := service.PublicIdentity(); err == nil && id != "" {
			advertiser.SetServerID(id)
		}
	}
	publish()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			publish()
		}
	}
}

func superviseRemoteAccess(service *remoteaccess.Service) {
	if service == nil {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		summary, err := service.Supervise(ctx)
		if err != nil {
			log.Printf("[remote-access] supervise failed: %v", err)
			return
		}
		if summary.Started || summary.Stopped || summary.Updated > 0 {
			log.Printf("[remote-access] supervise active=%d started=%t stopped=%t updated=%d", summary.Active, summary.Started, summary.Stopped, summary.Updated)
		}
	}
	run()
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		run()
	}
}

type countingWriter struct {
	total int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	cw.total += int64(len(p))
	return len(p), nil
}

func clearLegacyAppearanceOverridesOnce(cacheDir string, userSettingsService *user_settings.Service, clientSettingsService *client_settings.Service) {
	markerPath := filepath.Join(cacheDir, ".appearance-overrides-cleared-v1")
	if _, err := os.Stat(markerPath); err == nil {
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("[appearance-migration] warning: could not read migration marker: %v", err)
		return
	}

	profileCount, err := userSettingsService.ClearAppearanceOverrides()
	if err != nil {
		log.Printf("[appearance-migration] warning: failed to clear profile appearance overrides: %v", err)
		return
	}
	clientCount, err := clientSettingsService.ClearAppearanceOverrides()
	if err != nil {
		log.Printf("[appearance-migration] warning: failed to clear client appearance overrides: %v", err)
		return
	}

	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		log.Printf("[appearance-migration] warning: failed to create cache dir for marker: %v", err)
		return
	}
	if err := os.WriteFile(markerPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
		log.Printf("[appearance-migration] warning: failed to write migration marker: %v", err)
		return
	}

	log.Printf("[appearance-migration] cleared legacy appearance overrides: profiles=%d clients=%d", profileCount, clientCount)
}

func warmUpUsenetArticle(ctx context.Context, manager pool.Manager, messageID string, groups []string) error {
	slog.Info("startup NNTP warmup begin",
		"article_id", messageID,
		"groups", groups,
	)

	cp, err := manager.GetPool()
	if err != nil {
		return fmt.Errorf("get pool: %w", err)
	}

	cw := &countingWriter{}
	writer := io.Writer(cw)

	start := time.Now()
	bytes, err := cp.Body(ctx, messageID, writer, groups)
	duration := time.Since(start)

	if err != nil {
		slog.Warn("startup NNTP warmup error",
			"article_id", messageID,
			"bytes", bytes,
			"counted", cw.total,
			"duration", duration,
			"error", err,
		)
		return err
	}

	slog.Info("startup NNTP warmup complete",
		"article_id", messageID,
		"bytes", bytes,
		"counted", cw.total,
		"duration", duration,
	)

	return nil
}

// jellyfinBridgeController adapts the bridge controller to the admin API.
type jellyfinBridgeController struct{ c *jellyfinbridge.Controller }

func (a jellyfinBridgeController) Apply(cfg config.JellyfinBridgeSettings) error {
	return a.c.Apply(cfg)
}

func (a jellyfinBridgeController) Status() handlers.JellyfinBridgeStatus {
	st := a.c.Status()
	return handlers.JellyfinBridgeStatus{Running: st.Running, Port: st.Port, ServerID: st.ServerID, Error: st.Error}
}

// plexBridgeController adapts the bridge controller to the admin API.
type plexBridgeController struct{ c *plexbridge.Controller }

func (a plexBridgeController) Apply(cfg config.PlexBridgeSettings) error { return a.c.Apply(cfg) }

func (a plexBridgeController) Status() handlers.PlexBridgeStatus {
	st := a.c.Status()
	out := handlers.PlexBridgeStatus{Running: st.Running, Port: st.Port, MachineID: st.MachineID, Error: st.Error, OwnError: st.OwnError, Refused: st.Refused, LocalLocked: st.LocalLocked}
	if st.PlexTV != nil {
		out.PlexTV = st.PlexTV
	}
	if len(st.Own) > 0 {
		out.Own = st.Own
	}
	return out
}

func (a plexBridgeController) Link() (string, error) { return a.c.Link() }

func (a plexBridgeController) Claim(ctx context.Context, code string) error {
	return a.c.Claim(ctx, code)
}

func (a plexBridgeController) Unlink(ctx context.Context) error { return a.c.Unlink(ctx) }

func (a plexBridgeController) Sync(ctx context.Context) error { return a.c.Sync(ctx) }

func (a plexBridgeController) Own(profileID, accountID string) any {
	return a.c.Own(profileID, accountID)
}

func (a plexBridgeController) LinkOwn(ctx context.Context, profileID, accountID string) (string, error) {
	return a.c.LinkOwn(ctx, profileID, accountID)
}

func (a plexBridgeController) UnlinkOwn(ctx context.Context, profileID string) error {
	return a.c.UnlinkOwn(ctx, profileID)
}

// bridgeWatchRooms hands the watch rooms to the Jellyfin bridge (SyncPlay)
// only when they exist: a nil *Service in the interface would look set.
func bridgeWatchRooms(service *watchrooms.Service) jellyfinbridge.WatchRoomService {
	if service == nil {
		return nil
	}
	return service
}

// bridgeRecordingCommercials gives the Jellyfin bridge comskip's commercial
// breaks when recording is available.
func bridgeRecordingCommercials(service *recordings.Service) func(string) []models.CommercialBreak {
	if service == nil {
		return nil
	}
	return service.Commercials
}

// bridgeRecordingPlayback lets the Jellyfin bridge report playback of
// recordings (for "keep until watched" rules) when recording is available.
func bridgeRecordingPlayback(service *recordings.Service) func(string, string, float64, float64) {
	if service == nil {
		return nil
	}
	return service.NoteRecordingPlayback
}

// bridgeRecordingWatched lets the Jellyfin bridge mark recordings played or
// unplayed when recording is available.
func bridgeRecordingWatched(service *recordings.Service) func(string, string, bool) error {
	if service == nil {
		return nil
	}
	return service.SetWatched
}

// bridgeRecordingFrame gives the Jellyfin bridge stills from recordings when
// recording is available.
func bridgeRecordingFrame(service *recordings.Service) func(context.Context, string, int) ([]byte, error) {
	if service == nil {
		return nil
	}
	return service.Frame
}

// bridgeRecordings hands a recordings handler to the Jellyfin bridge only
// when recording is available.
func bridgeRecordings(service *recordings.Service, h http.HandlerFunc) http.HandlerFunc {
	if service == nil {
		return nil
	}
	return h
}

// bridgeChannelFavorites gives the Jellyfin bridge the favourite channels of
// a profile's Live TV settings, the ones mediastorm's own apps show.
func bridgeChannelFavorites(service *user_settings.Service) func(string) []string {
	if service == nil {
		return nil
	}
	return func(profileID string) []string {
		settings, err := service.Get(profileID)
		if err != nil || settings == nil {
			return nil
		}
		return settings.LiveTV.FavoriteChannels
	}
}

// bridgeSetChannelFavorite lets the Jellyfin bridge add a channel to a
// profile's favourites or remove it, changing nothing else in its settings.
func bridgeSetChannelFavorite(service *user_settings.Service) func(string, string, bool) error {
	if service == nil {
		return nil
	}
	return service.SetFavoriteChannel
}
