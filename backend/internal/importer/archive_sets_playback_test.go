package importer_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"novastream/config"
	"novastream/internal/importer"
	"novastream/internal/integration"
	"novastream/internal/nzb/metadata"
	metapb "novastream/internal/nzb/metadata/proto"
	"novastream/models"
	"novastream/services/playback"
)

// playbackMetadata gives the playback service the metadata of real imports.
type playbackMetadata struct{ *metadata.MetadataService }

func (m playbackMetadata) GetFileMetadata(virtualPath string) (*metapb.FileMetadata, error) {
	return m.ReadFileMetadata(virtualPath)
}

// The pack is fetched, imported and opened the way a play request does it.
func TestRequestedEpisodeIsPlayedFromPackWithOneRarSetPerEpisode(t *testing.T) {
	const episodes = 3
	for name, innerName := range map[string]func(int) string{
		"named files":         func(ep int) string { return fmt.Sprintf("Show.S01E%02d.1080p.WEB-GRP.mkv", ep) },
		"same name every set": func(int) string { return "video.mkv" },
		"scrambled names":     func(ep int) string { return fmt.Sprintf("%032x.mkv", ep*7919) },
	} {
		for _, pack := range []struct{ title, archive string }{
			{"Show.S01.1080p.WEB-GRP", "Show.S01E%02d.1080p.WEB-GRP"},
			{"Show.S01E01-E03.1080p.WEB-GRP", "Show.S01E%02d.1080p.WEB-GRP"},
			{"Show.S01E01-E03.1080p.WEB-GRP", "Show.S01.E%02d.1080p.WEB-GRP"},
			{"[Group] Show - 01-03 [1080p]", "[Group] Show - %02d [1080p]"},
			{"[Group] Show - 01-03 [1080p]", "[Group] Show - %02d"},
		} {
			for broken := range episodes + 1 {
				t.Run(fmt.Sprintf("%s, %s, %s, broken episode %d", name, pack.title, pack.archive, broken), func(t *testing.T) {
					archiveName := func(ep int) string { return fmt.Sprintf(pack.archive, ep) }
					playPack(t, pack.title, episodes, broken, archiveName, innerName)
				})
			}
		}
	}
}

func playPack(t *testing.T, title string, episodes, broken int, archiveName, innerName func(int) string) {
	ctx := context.Background()
	dir := t.TempDir()
	poolManager, nzb, payloads := importer.NewSeasonPackForTest(t, episodes, broken, archiveName, innerName)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", title+".nzb"))
		_, _ = w.Write(nzb)
	}))
	t.Cleanup(srv.Close)

	cfg := config.NewManager(filepath.Join(dir, "settings.json"))
	require.NoError(t, cfg.Save(config.DefaultSettings()))
	metadataRoot := filepath.Join(dir, "metadata")
	system, err := integration.NewNzbSystem(integration.NzbConfig{
		QueueDatabasePath:   filepath.Join(dir, "queue.db"),
		MetadataRootPath:    metadataRoot,
		MaxProcessorWorkers: 1,
		MaxDownloadWorkers:  2,
	}, poolManager, config.NewConfigAdapter(cfg).GetConfigGetter())
	require.NoError(t, err)
	t.Cleanup(func() { _ = system.Close() })
	service := playback.NewService(cfg, system, playbackMetadata{metadata.NewMetadataService(metadataRoot)})

	for episode := 1; episode <= episodes+1; episode++ { // the last one is not in the pack
		resolution, err := service.Resolve(ctx, models.NZBResult{
			Title:        title,
			DownloadURL:  srv.URL + "/pack.nzb",
			ServiceType:  models.ServiceTypeUsenet,
			EpisodeCount: episodes,
			Attributes:   map[string]string{"targetSeason": "1", "targetEpisode": strconv.Itoa(episode), "absoluteEpisodeNumber": strconv.Itoa(episode)},
		})
		if episode == broken || episode > episodes {
			require.ErrorIs(t, err, playback.ErrEpisodeNotInRelease, "episode %d", episode)
			continue
		}
		require.NoError(t, err, "episode %d", episode)
		file, err := system.FileSystem().Open(strings.TrimPrefix(resolution.WebDAVPath, "/webdav"))
		require.NoError(t, err)
		got, err := io.ReadAll(file)
		_ = file.Close()
		require.NoError(t, err)
		require.Equal(t, payloads[episode-1], got, "episode %d", episode)
	}
}

// A pack from an older importer is checked against its NZB, but it still plays
// if that is gone.
func TestOldImportIsPlayedIfItsNZBIsGone(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	episode := func(ep int) string { return fmt.Sprintf("Show.S01E%02d.1080p.WEB-GRP", ep) }
	poolManager, nzb, _ := importer.NewSeasonPackForTest(t, 2, 0, episode, func(ep int) string { return episode(ep) + ".mkv" })
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "gone", http.StatusGone)
	}))
	t.Cleanup(srv.Close)

	cfg := config.NewManager(filepath.Join(dir, "settings.json"))
	require.NoError(t, cfg.Save(config.DefaultSettings()))
	metadataRoot := filepath.Join(dir, "metadata")
	system, err := integration.NewNzbSystem(integration.NzbConfig{
		QueueDatabasePath:   filepath.Join(dir, "queue.db"),
		MetadataRootPath:    metadataRoot,
		MaxProcessorWorkers: 1,
		MaxDownloadWorkers:  2,
	}, poolManager, config.NewConfigAdapter(cfg).GetConfigGetter())
	require.NoError(t, err)
	t.Cleanup(func() { _ = system.Close() })
	source := importer.ResolvedNZBSource{DownloadURL: srv.URL + "/pack.nzb", Title: "Show.S01.1080p.WEB-GRP"}
	_, err = system.ImporterService().ProcessNZBImmediatelyWithSource(ctx, "old-pack.nzb", nzb, source)
	require.NoError(t, err)

	service := playback.NewService(cfg, system, playbackMetadata{metadata.NewMetadataService(metadataRoot)})
	play := func() (*models.PlaybackResolution, error) {
		return service.Resolve(ctx, models.NZBResult{
			Title:       source.Title,
			DownloadURL: source.DownloadURL,
			ServiceType: models.ServiceTypeUsenet,
			Attributes:  map[string]string{"targetSeason": "1", "targetEpisode": "2"},
		})
	}
	want, err := play()
	require.NoError(t, err)
	require.Zero(t, requests.Load())

	system.ImporterService().ForgetImporterVersionForTest(t)
	got, err := play()
	require.NoError(t, err)
	require.Equal(t, want.WebDAVPath, got.WebDAVPath)
	require.NotZero(t, requests.Load(), "the NZB may tell that files are missing")
}
