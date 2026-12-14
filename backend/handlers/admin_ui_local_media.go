package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gorilla/mux"
	"novastream/models"
	"novastream/services/localmedia"
	"novastream/services/remotemedia"
)

func (h *AdminUIHandler) SetLibraryAccess(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.libraryAccessService == nil {
		http.Error(w, "library access service unavailable", http.StatusServiceUnavailable)
		return
	}
	libraryID := strings.TrimSpace(mux.Vars(r)["libraryID"])
	exists := false
	if library, _ := h.localMediaService.GetLibrary(r.Context(), libraryID); library != nil {
		exists = true
	}
	if !exists && h.remoteMediaService != nil {
		if library, _ := h.remoteMediaService.GetLibrary(r.Context(), libraryID); library != nil {
			exists = true
		}
	}
	if !exists {
		http.Error(w, "library not found", http.StatusNotFound)
		return
	}
	var policy models.LibraryAccessPolicy
	if err := json.NewDecoder(r.Body).Decode(&policy); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	policy.LibraryID = libraryID
	if err := h.libraryAccessService.Set(r.Context(), policy); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	saved, err := h.libraryAccessService.Get(r.Context(), libraryID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(saved)
}

func (h *AdminUIHandler) UpdateLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	var input models.LocalMediaLibraryCreateInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	library, err := h.localMediaService.UpdateLibrary(r.Context(), id, input)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, localmedia.ErrLibraryScanning) {
			status = http.StatusConflict
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(library)
}

func (h *AdminUIHandler) DeleteLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	if h.remoteMediaService != nil {
		if remote, _ := h.remoteMediaService.GetLibrary(r.Context(), id); remote != nil {
			if err := h.remoteMediaService.DeleteLibrary(r.Context(), id); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err := h.localMediaService.DeleteLibrary(r.Context(), id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *AdminUIHandler) ScanLocalMediaLibrary(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	if h.remoteMediaService != nil {
		if remote, _ := h.remoteMediaService.GetLibrary(r.Context(), id); remote != nil {
			count, err := h.remoteMediaService.Sync(r.Context(), id)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]int{"discovered": count, "matched": count})
			return
		}
	}
	summary, err := h.localMediaService.StartScan(r.Context(), id)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, localmedia.ErrLibraryScanning) {
			status = http.StatusConflict
		}
		if errors.Is(err, localmedia.ErrLibraryNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// Async local scans return Accepted so the admin UI is not blocked; poll libraries for progress.
	if summary.Async {
		w.WriteHeader(http.StatusAccepted)
	}
	_ = json.NewEncoder(w).Encode(summary)
}

func (h *AdminUIHandler) ListLocalMediaItems(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("offset")))
	listQuery := models.LocalMediaItemListQuery{
		Filter:         r.URL.Query().Get("filter"),
		Sort:           r.URL.Query().Get("sort"),
		Dir:            r.URL.Query().Get("dir"),
		Query:          r.URL.Query().Get("query"),
		Limit:          limit,
		Offset:         offset,
		IncludeMissing: true,
	}
	var items *models.LocalMediaItemListResult
	var err error
	if h.remoteMediaService != nil {
		if remoteLibrary, remoteErr := h.remoteMediaService.GetLibrary(r.Context(), id); remoteErr != nil {
			err = remoteErr
		} else if remoteLibrary != nil {
			groups, remoteErr := h.remoteMediaService.ListGroups(r.Context(), id, models.LocalMediaItemListQuery{Limit: 200, IncludeMissing: true})
			if remoteErr != nil {
				err = remoteErr
			} else {
				flat := []models.LocalMediaItem{}
				for _, group := range groups.Groups {
					flat = append(flat, group.Items...)
					for _, season := range group.Seasons {
						for _, episode := range season.Episodes {
							flat = append(flat, episode.Items...)
						}
					}
				}
				items = &models.LocalMediaItemListResult{Items: flat, Total: len(flat), Limit: 200}
			}
		}
	}
	if items == nil && err == nil {
		items, err = h.localMediaService.ListItems(r.Context(), id, listQuery)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if items == nil {
		items = &models.LocalMediaItemListResult{Items: []models.LocalMediaItem{}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(items)
}

func (h *AdminUIHandler) ListLocalMediaGroups(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	id := mux.Vars(r)["libraryID"]
	limit, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("offset")))
	listQuery := models.LocalMediaItemListQuery{
		Filter:         r.URL.Query().Get("filter"),
		Sort:           r.URL.Query().Get("sort"),
		Dir:            r.URL.Query().Get("dir"),
		Query:          r.URL.Query().Get("query"),
		Limit:          limit,
		Offset:         offset,
		IncludeMissing: true,
		// Cards mode returns lightweight group summaries (no items/seasons, no live
		// metadata enrichment) for fast shelf rendering in the web player.
		IncludeCards: strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include")), "cards"),
	}
	var groups *models.LocalMediaGroupListResult
	var err error
	if h.remoteMediaService != nil {
		if remoteLibrary, remoteErr := h.remoteMediaService.GetLibrary(r.Context(), id); remoteErr != nil {
			err = remoteErr
		} else if remoteLibrary != nil {
			groups, err = h.remoteMediaService.ListGroups(r.Context(), id, listQuery)
		}
	}
	if groups == nil && err == nil {
		groups, err = h.localMediaService.ListGroups(r.Context(), id, listQuery)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if groups == nil {
		groups = &models.LocalMediaGroupListResult{Groups: []models.LocalMediaItemGroup{}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(groups)
}

// GetRemoteMediaArtwork serves Plex/Jellyfin artwork under the admin/account
// cookie-authenticated route. The regular /api artwork route uses app session
// authentication and is not accessible to an admin page's plain <img> tag.
func (h *AdminUIHandler) GetRemoteMediaArtwork(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.NotFound(w, r)
		return
	}
	resp, err := h.remoteMediaService.OpenArtwork(
		r.Context(),
		strings.TrimSpace(mux.Vars(r)["itemID"]),
		strings.TrimSpace(mux.Vars(r)["kind"]),
	)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	remotemedia.CopyArtwork(w, resp)
}

func (h *AdminUIHandler) DiscoverRemoteMediaLibraries(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
		return
	}
	libraries, err := h.remoteMediaService.Discover(r.Context(), r.URL.Query().Get("provider"), r.URL.Query().Get("accountId"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(libraries)
}

func (h *AdminUIHandler) DiscoverRemoteMediaServers(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("provider")), models.MediaSourcePlex) {
		http.Error(w, "server discovery is only available for Plex", http.StatusBadRequest)
		return
	}
	servers, err := h.remoteMediaService.DiscoverPlexServers(r.URL.Query().Get("accountId"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(servers)
}

func (h *AdminUIHandler) VerifyRemoteMediaServer(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	if h.remoteMediaService == nil {
		http.Error(w, "remote media service unavailable", http.StatusServiceUnavailable)
		return
	}
	var input struct {
		Provider  string `json:"provider"`
		AccountID string `json:"accountId"`
		ServerID  string `json:"serverId"`
		ServerURL string `json:"serverUrl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(input.Provider), models.MediaSourcePlex) {
		http.Error(w, "server verification is only available for Plex", http.StatusBadRequest)
		return
	}
	verified, err := h.remoteMediaService.VerifyPlexServer(r.Context(), input.AccountID, input.ServerID, input.ServerURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(verified)
}

func (h *AdminUIHandler) SearchLocalMediaMetadata(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	mediaType := strings.TrimSpace(r.URL.Query().Get("mediaType"))
	results, err := h.localMediaService.SearchMetadata(r.Context(), query, mediaType)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if results == nil {
		results = []models.SearchResult{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(results)
}

func (h *AdminUIHandler) BrowseLocalMediaDirectories(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	listing, err := h.localMediaService.BrowseDirectories(r.URL.Query().Get("path"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(listing)
}

func (h *AdminUIHandler) UpdateLocalMediaItemMatch(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	itemID := mux.Vars(r)["itemID"]
	var input models.LocalMediaMatchInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	item, err := h.localMediaService.UpdateItemMatch(r.Context(), itemID, input)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(item)
}

func (h *AdminUIHandler) DeleteLocalMediaItem(w http.ResponseWriter, r *http.Request) {
	if !h.requireLocalMediaAdmin(w, r) {
		return
	}
	itemID := mux.Vars(r)["itemID"]
	if err := h.localMediaService.DeleteItem(r.Context(), itemID); err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, localmedia.ErrItemNotFound) {
			status = http.StatusNotFound
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
