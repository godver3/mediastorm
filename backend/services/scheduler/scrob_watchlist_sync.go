package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/models"
	"novastream/services/scrob"
)

// Scrob watchlist sync. Scrob keeps its watchlist as an ordinary list (named
// "Watchlist" by its own Trakt/MDBList imports), so the task targets the list
// in scrobListId, or else the list named "Watchlist", creating it on the first
// export. Directions and removal rules match the MDBList watchlist sync.

type scrobWatchlistTarget struct {
	client  *scrob.Client
	account *config.ScrobAccount
	listID  int // 0 until created
	token   string
}

func (t *scrobWatchlistTarget) login(ctx context.Context) error {
	if t.token != "" {
		return nil
	}
	code := ""
	if strings.TrimSpace(t.account.TOTPSecret) != "" {
		var err error
		if code, err = scrob.GenerateTOTPCode(t.account.TOTPSecret, time.Now().UTC()); err != nil {
			return err
		}
	}
	token, err := t.client.Login(ctx, t.account.BaseURL, t.account.APIKey, t.account.Username, t.account.Password, code)
	if err != nil {
		return fmt.Errorf("Scrob login (writes need the account username and password): %w", err)
	}
	t.token = token
	return nil
}

// resolveScrobWatchlist finds the task's list. found is false when no list
// is configured and none is named "Watchlist".
func resolveScrobWatchlist(ctx context.Context, client *scrob.Client, account *config.ScrobAccount, rawListID string) (listID int, found bool, err error) {
	if rawListID = strings.TrimSpace(rawListID); rawListID != "" {
		id, convErr := strconv.Atoi(rawListID)
		if convErr != nil || id <= 0 {
			return 0, false, fmt.Errorf("invalid scrobListId %q", rawListID)
		}
		return id, true, nil
	}
	lists, err := client.GetLists(ctx, account.BaseURL, account.APIKey)
	if err != nil {
		return 0, false, err
	}
	for _, l := range lists {
		if strings.EqualFold(strings.TrimSpace(l.Name), scrob.WatchlistName) {
			return l.ID, true, nil
		}
	}
	return 0, false, nil
}

func (s *Service) executeScrobWatchlistSync(task config.ScheduledTask) (SyncResult, error) {
	s.mu.RLock()
	client := s.scrobClient
	s.mu.RUnlock()
	if client == nil {
		return SyncResult{}, errors.New("Scrob client not configured")
	}
	profileID, err := s.resolveTaskProfileID(task)
	if err != nil {
		return SyncResult{}, err
	}
	accountID := strings.TrimSpace(task.Config["scrobAccountId"])
	if accountID == "" || profileID == "" {
		return SyncResult{}, errors.New("missing scrobAccountId or profileId in task config")
	}
	direction := task.Config["syncDirection"]
	if direction == "" {
		direction = "source_to_target"
	}
	if direction != "source_to_target" && direction != "target_to_source" && direction != "bidirectional" {
		return SyncResult{}, fmt.Errorf("unknown sync direction: %s", direction)
	}
	deleteBehavior := task.Config["deleteBehavior"]
	if deleteBehavior == "" {
		deleteBehavior = "additive"
	}
	dryRun := task.Config["dryRun"] == "true"

	settings, err := s.configManager.Load()
	if err != nil {
		return SyncResult{}, fmt.Errorf("load settings: %w", err)
	}
	account := settings.Scrob.GetAccountByID(accountID)
	if account == nil {
		return SyncResult{}, errors.New("Scrob account not found")
	}
	if strings.TrimSpace(account.BaseURL) == "" || strings.TrimSpace(account.APIKey) == "" {
		return SyncResult{}, errors.New("Scrob account requires a base URL and API key")
	}

	var tracker *watchlistRemovalTracker
	if direction == "bidirectional" {
		if tracker, err = s.newWatchlistRemovalTracker(task.ID, "scrob", accountID, profileID); err != nil {
			return SyncResult{}, err
		}
	}
	syncSource := fmt.Sprintf("scrob:%s:%s", accountID, task.ID)
	return s.syncScrobWatchlist(client, account, task.Config["scrobListId"], profileID, direction, syncSource, deleteBehavior, watchlistSyncSince(task), dryRun, tracker)
}

type scrobWatchlistRemote struct {
	item  scrob.ListItem
	input models.WatchlistUpsert
}

func (s *Service) scrobWatchlistUpsert(item scrob.ListItem, syncSource string, now time.Time) (models.WatchlistUpsert, bool) {
	var mediaType string
	switch item.Media.Type {
	case "movie":
		mediaType = "movie"
	case "series", "show", "tv":
		mediaType = "series"
	default:
		return models.WatchlistUpsert{}, false // episodes and people have no watchlist equivalent
	}
	if item.Media.TMDBID <= 0 {
		return models.WatchlistUpsert{}, false
	}
	ext := map[string]string{"tmdb": strconv.Itoa(item.Media.TMDBID)}
	year := 0
	if len(item.Media.ReleaseDate) >= 4 {
		year, _ = strconv.Atoi(item.Media.ReleaseDate[:4])
	}
	return s.enrichSyncedWatchlistIdentity("Scrob", models.WatchlistUpsert{
		ID:          preferredWatchlistSourceID(ext),
		MediaType:   mediaType,
		Name:        item.Media.Title,
		Year:        year,
		ExternalIDs: ext,
		SyncSource:  syncSource,
		SyncedAt:    &now,
	}), true
}

// syncScrobWatchlist handles all three directions. tracker (bidirectional
// only, nil without a snapshot store) decides which local items were removed
// on Scrob.
func (s *Service) syncScrobWatchlist(client *scrob.Client, account *config.ScrobAccount, rawListID, profileID, direction, syncSource, deleteBehavior string, since *time.Time, dryRun bool, tracker *watchlistRemovalTracker) (SyncResult, error) {
	now := time.Now().UTC()
	result := SyncResult{DryRun: dryRun}
	importing := direction != "target_to_source"
	exporting := direction != "source_to_target"
	propagateDeletes := deleteBehavior != "additive"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	listID, found, err := resolveScrobWatchlist(ctx, client, account, rawListID)
	if err != nil {
		return result, err
	}
	if !found && !exporting {
		return result, fmt.Errorf("Scrob has no list named %q; create it in Scrob or set a list ID", scrob.WatchlistName)
	}
	target := &scrobWatchlistTarget{client: client, account: account, listID: listID}

	var remoteItems []scrob.ListItem
	if found {
		detail, err := client.GetList(ctx, account.BaseURL, account.APIKey, listID)
		if err != nil {
			return result, err
		}
		remoteItems = detail.Items
	}
	remote := make([]scrobWatchlistRemote, 0, len(remoteItems))
	remoteKeys := make(map[string]bool)
	for _, item := range remoteItems {
		input, ok := s.scrobWatchlistUpsert(item, syncSource, now)
		if !ok {
			continue
		}
		remote = append(remote, scrobWatchlistRemote{item: item, input: input})
		for _, key := range schedulerWatchlistMatchKeys(input.MediaType, input.ID, input.ExternalIDs) {
			remoteKeys[key] = true
		}
	}
	log.Printf("[scheduler] Fetched %d items from Scrob list %d (%d usable)", len(remoteItems), listID, len(remote))
	tracker.setRemote(remoteKeys)

	localItems, err := s.watchlistService.List(profileID)
	if err != nil {
		return result, fmt.Errorf("list local items: %w", err)
	}
	localKeys := make(map[string]bool)
	for _, item := range localItems {
		for _, key := range schedulerWatchlistMatchKeys(item.MediaType, item.ID, item.ExternalIDs) {
			localKeys[key] = true
		}
	}

	type scrobAdd struct {
		tmdbID    int
		mediaType string
		item      models.WatchlistItem
	}
	var adds []scrobAdd
	var removes []scrob.ListItem
	synced := 0

	// Scrob → local: import new items, or push local removals to Scrob.
	for _, r := range remote {
		input := r.input
		if schedulerWatchlistHasAnyKey(localKeys, input.MediaType, input.ID, input.ExternalIDs) {
			if importing && !dryRun {
				if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
					logWatchlistImportError("Scrob", r.item.Media.Title, err)
				}
			}
			continue
		}
		if exporting && propagateDeletes {
			removedLocally := since != nil && s.watchlistService.RemovedSince(profileID, input.MediaType, input.ID, input.ExternalIDs, *since)
			// target_to_source mirror makes Scrob match local exactly.
			if removedLocally || (!importing && deleteBehavior == "mirror") {
				if dryRun {
					result.ToRemove = append(result.ToRemove, config.DryRunItem{Name: r.item.Media.Title + " (from Scrob)", MediaType: input.MediaType, ID: input.ID})
				} else {
					removes = append(removes, r.item)
				}
				continue
			}
		}
		if !importing {
			continue
		}
		if dryRun {
			if s.watchlistService.RemovedSince(profileID, input.MediaType, input.ID, input.ExternalIDs, time.Time{}) {
				continue // the import skips items the user removed locally
			}
			result.ToAdd = append(result.ToAdd, config.DryRunItem{Name: r.item.Media.Title + " (from Scrob)", MediaType: input.MediaType, ID: input.ID})
			synced++
			continue
		}
		if _, err := s.watchlistService.AddOrUpdate(profileID, input); err != nil {
			logWatchlistImportError("Scrob", r.item.Media.Title, err)
			continue
		}
		log.Printf("[scheduler] Imported from Scrob: %s", r.item.Media.Title)
		synced++
	}

	// local → Scrob: export new local items, or apply Scrob removals locally.
	for _, item := range localItems {
		if schedulerWatchlistHasAnyKey(remoteKeys, item.MediaType, item.ID, item.ExternalIDs) {
			continue
		}
		if importing && propagateDeletes {
			var removedOnScrob bool
			switch {
			case !exporting:
				// Import only: "delete" removes what this task synced, "mirror" everything.
				removedOnScrob = deleteBehavior == "mirror" || item.SyncSource == syncSource
			case tracker != nil:
				removedOnScrob = tracker.removedRemotely(item)
			default:
				removedOnScrob = item.SyncSource == syncSource
			}
			if removedOnScrob {
				if dryRun {
					result.ToRemove = append(result.ToRemove, config.DryRunItem{Name: item.Name, MediaType: item.MediaType, ID: item.ID})
					continue
				}
				remove := s.watchlistService.RemoveSynced
				if tracker != nil {
					// Record it like a user removal so the other watchlist
					// syncs remove it too instead of importing it back.
					remove = s.watchlistService.Remove
				}
				if ok, err := remove(profileID, item.MediaType, item.ID); err != nil {
					log.Printf("[scheduler] Failed to remove watchlist item %s: %v", item.Name, err)
				} else if ok {
					log.Printf("[scheduler] Removed watchlist item no longer on Scrob: %s", item.Name)
				}
				continue
			}
		}
		if !exporting {
			continue
		}
		if item.MediaType != "movie" && item.MediaType != "series" {
			continue
		}
		tmdbID := extractSimklIDs(item.MediaType, item.ID, "", item.ExternalIDs).TMDB
		if tmdbID <= 0 {
			log.Printf("[scheduler] Skipping export of %s: no TMDB ID for Scrob", item.Name)
			continue
		}
		if dryRun {
			result.ToAdd = append(result.ToAdd, config.DryRunItem{Name: item.Name + " (to Scrob)", MediaType: item.MediaType, ID: item.ID})
			synced++
			continue
		}
		adds = append(adds, scrobAdd{tmdbID: tmdbID, mediaType: item.MediaType, item: item})
	}

	if !dryRun && len(adds) > 0 {
		if err := target.login(ctx); err != nil {
			return result, err
		}
		if target.listID == 0 {
			created, err := client.CreateList(ctx, account.BaseURL, account.APIKey, target.token, scrob.WatchlistName)
			if err != nil {
				return result, err
			}
			target.listID = created.ID
			log.Printf("[scheduler] Created Scrob list %q (id %d)", scrob.WatchlistName, created.ID)
		}
		exported := 0
		for _, a := range adds {
			if err := client.AddListItem(ctx, account.BaseURL, account.APIKey, target.token, target.listID, a.tmdbID, a.mediaType); err != nil {
				log.Printf("[scheduler] Failed to add %s to Scrob list: %v", a.item.Name, err)
				continue
			}
			exported++
			synced++
			if importing && tracker == nil {
				// Without snapshots the marker is how a later removal on Scrob
				// is recognised.
				if _, err := s.watchlistService.AddOrUpdate(profileID, models.WatchlistUpsert{ID: a.item.ID, MediaType: a.item.MediaType, SyncSource: syncSource, SyncedAt: &now}); err != nil {
					log.Printf("[scheduler] Failed to mark %s as synced to Scrob: %v", a.item.Name, err)
				}
			}
		}
		log.Printf("[scheduler] Exported %d/%d items to Scrob list %d", exported, len(adds), target.listID)
	}

	removalFailed := false
	if !dryRun && len(removes) > 0 {
		if err := target.login(ctx); err != nil {
			return result, err
		}
		for _, item := range removes {
			if err := client.RemoveListItem(ctx, account.BaseURL, account.APIKey, target.token, target.listID, item.ID); err != nil {
				log.Printf("[scheduler] Failed to remove %s from Scrob list: %v", item.Media.Title, err)
				removalFailed = true
				continue
			}
			log.Printf("[scheduler] Removed from Scrob list (not on local watchlist): %s", item.Media.Title)
		}
	}
	if !dryRun {
		if err := s.saveWatchlistRemovalSnapshot(tracker); err != nil {
			log.Printf("[scheduler] %v", err)
		}
	}
	// A failed removal keeps the previous cursor so the next run retries it.
	if !removalFailed {
		result.Config = map[string]string{watchlistSyncCursorKey: now.Format(time.RFC3339Nano)}
	}
	result.Count = synced
	return result, nil
}
