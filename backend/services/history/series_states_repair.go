package history

import (
	"context"
	"sync"
	"time"

	"novastream/models"
)

// Collect hidden markers for the late suppression pass below. Early
// suppression (hiddenSeriesIDs) only catches rows the canonical map can
// link; once states are metadata-enriched we can also suppress groups that
// match a marker only through metadata external IDs.
type hiddenMarkerInfo struct {
	mediaType   string
	seriesID    string
	itemID      string
	externalIDs map[string]string
	updatedAt   time.Time
}

type episodePosition struct {
	season  int
	episode int
}

// Process series in parallel
type seriesTask struct {
	seriesID   string
	info       models.WatchHistoryItem
	episodes   []models.WatchHistoryItem
	lifetime   []models.WatchHistoryItem
	unwatched  []models.WatchHistoryItem
	history    []models.WatchHistoryItem
	activityAt time.Time
	inProgress *models.PlaybackProgress
	promoted   map[string]struct{}
	returning  bool
}

func (s *Service) buildSeriesStatesWithIdentityRepair(ctx context.Context, userID string, onlyInProgress, allowRepair bool) ([]models.SeriesWatchState, error) {
	sb := &seriesStateBuild{
		s:              s,
		ctx:            ctx,
		userID:         userID,
		onlyInProgress: onlyInProgress,
		allowRepair:    allowRepair,
	}
	if sb.collectWatchState() {
		return sb.ret0, sb.ret1
	}
	sb.planMetadataLookups()
	sb.resolveSeriesStates()
	if sb.resolveMoviesAndFinish() {
		return sb.ret0, sb.ret1
	}
	return sb.ret0, sb.ret1
}

// seriesStateBuild carries what the phases of buildSeriesStatesWithIdentityRepair share.
type seriesStateBuild struct {
	s                             *Service
	ctx                           context.Context
	userID                        string
	onlyInProgress                bool
	allowRepair                   bool
	progressItems                 []models.PlaybackProgress
	watchedEpisodeProviderTokens  map[string]time.Time
	hiddenMarkers                 []hiddenMarkerInfo
	inProgressBySeriesCache       map[string]*models.PlaybackProgress
	seriesEpisodes                map[string][]models.WatchHistoryItem
	seriesLifetimeEpisodes        map[string][]models.WatchHistoryItem
	seriesLifetimeUnwatched       map[string][]models.WatchHistoryItem
	seriesHistory                 map[string][]models.WatchHistoryItem
	seriesActivityAt              map[string]time.Time
	seriesInfo                    map[string]models.WatchHistoryItem
	promotedCorruptedGapsBySeries map[string]map[string]struct{}
	returningSeries               map[string]bool
	recentCutoff                  time.Time
	moviesToProcess               []*models.PlaybackProgress
	sem                           chan struct{}
	wg                            sync.WaitGroup
	mu                            sync.Mutex
	continueWatching              []models.SeriesWatchState
	identityRepairs               []episodeSeriesIdentityRepair
	repairLookups                 sync.Map
	seriesTasks                   []seriesTask
	ret0                          []models.SeriesWatchState
	ret1                          error
}
