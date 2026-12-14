package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"novastream/models"
	"novastream/services/history"
)

// GetWatchHistory returns watch history for a user (admin session auth)
// Supports pagination via query params: page (default 1), pageSize (default 50), mediaType (optional filter)
func (h *AdminUIHandler) GetWatchHistory(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "userId parameter required"})
		return
	}

	if h.historyService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "history service not available"})
		return
	}

	// Parse pagination params
	page := 1
	if p := r.URL.Query().Get("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}

	pageSize := 50
	if ps := r.URL.Query().Get("pageSize"); ps != "" {
		if parsed, err := strconv.Atoi(ps); err == nil && parsed > 0 {
			pageSize = parsed
		}
	}

	mediaTypeFilter := r.URL.Query().Get("mediaType")
	realOnly := !includeMarkedWatches(r)

	if userID == "all" {
		h.getAllScopedWatchHistory(w, r, page, pageSize, mediaTypeFilter, realOnly)
		return
	}

	result, err := h.historyService.ListWatchHistoryPaginated(userID, page, pageSize, mediaTypeFilter, realOnly)
	if err != nil {
		log.Printf("[admin] GetWatchHistory error for user %s: %v", userID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

type adminWatchHistoryItem struct {
	models.WatchHistoryItem
	ProfileID   string `json:"profileId,omitempty"`
	ProfileName string `json:"profileName,omitempty"`
}

type adminWatchHistoryPage struct {
	Items      []adminWatchHistoryItem `json:"items"`
	Total      int                     `json:"total"`
	Page       int                     `json:"page"`
	PageSize   int                     `json:"pageSize"`
	TotalPages int                     `json:"totalPages"`
}

func (h *AdminUIHandler) getAllScopedWatchHistory(w http.ResponseWriter, r *http.Request, page, pageSize int, mediaTypeFilter string, realOnly bool) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	scopedUsers := h.getScopedUsers(isAdmin, accountID)

	items := make([]adminWatchHistoryItem, 0)
	for _, user := range scopedUsers {
		userItems, err := h.historyService.ListWatchHistory(user.ID)
		if err != nil {
			log.Printf("[admin] GetWatchHistory error for user %s: %v", user.ID, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		// Collapse the same watch recorded under multiple identifier forms (absolute
		// vs seasonal episode numbering, tmdb- vs tvdb-form IDs), per profile, so it
		// shows once with the seasonal episode form.
		userItems = history.DedupeWatchHistory(userItems)
		if realOnly {
			userItems = history.FilterRealWatches(userItems)
		}
		for _, item := range userItems {
			if mediaTypeFilter != "" && item.MediaType != mediaTypeFilter {
				continue
			}
			items = append(items, adminWatchHistoryItem{
				WatchHistoryItem: item,
				ProfileID:        user.ID,
				ProfileName:      user.Name,
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].WatchedAt.Equal(items[j].WatchedAt) {
			if items[i].ProfileID == items[j].ProfileID {
				return items[i].ID < items[j].ID
			}
			return items[i].ProfileID < items[j].ProfileID
		}
		return items[i].WatchedAt.After(items[j].WatchedAt)
	})

	total := len(items)
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages < 1 {
		totalPages = 1
	}

	start := (page - 1) * pageSize
	end := start + pageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(adminWatchHistoryPage{
		Items:      items[start:end],
		Total:      total,
		Page:       page,
		PageSize:   pageSize,
		TotalPages: totalPages,
	})
}

// GetContinueWatching returns continue watching items for a user (admin session auth)
func (h *AdminUIHandler) GetContinueWatching(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("userId"))
	if userID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "userId parameter required"})
		return
	}

	if h.historyService == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "history service not available"})
		return
	}

	if userID == "all" {
		h.getAllScopedContinueWatching(w, r)
		return
	}

	items, err := h.historyService.ListContinueWatching(userID)
	if err != nil {
		log.Printf("[admin] GetContinueWatching error for user %s: %v", userID, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

type adminContinueWatchingItem struct {
	models.SeriesWatchState
	ProfileID   string `json:"profileId,omitempty"`
	ProfileName string `json:"profileName,omitempty"`
}

func (h *AdminUIHandler) getAllScopedContinueWatching(w http.ResponseWriter, r *http.Request) {
	isAdmin, accountID, _, _ := h.getPageRoleInfo(r)
	scopedUsers := h.getScopedUsers(isAdmin, accountID)

	items := make([]adminContinueWatchingItem, 0)
	for _, user := range scopedUsers {
		userItems, err := h.historyService.ListContinueWatching(user.ID)
		if err != nil {
			log.Printf("[admin] GetContinueWatching error for user %s: %v", user.ID, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		for _, item := range userItems {
			items = append(items, adminContinueWatchingItem{
				SeriesWatchState: item,
				ProfileID:        user.ID,
				ProfileName:      user.Name,
			})
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].UpdatedAt.Equal(items[j].UpdatedAt) {
			if items[i].ProfileID == items[j].ProfileID {
				return items[i].SeriesID < items[j].SeriesID
			}
			return items[i].ProfileID < items[j].ProfileID
		}
		return items[i].UpdatedAt.After(items[j].UpdatedAt)
	})

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

// TestSubtitlesRequest represents a request to test subtitle provider credentials.
type TestSubtitlesRequest struct {
	Username        string `json:"username"`
	Password        string `json:"password"`
	SubDLAPIKey     string `json:"subdlApiKey"`
	SubSourceAPIKey string `json:"subsourceApiKey"`
}

type subtitleProviderTestResult struct {
	Provider string `json:"provider"`
	Success  bool   `json:"success"`
	Message  string `json:"message,omitempty"`
	Error    string `json:"error,omitempty"`
}

// TestSubtitles tests configured subtitle provider credentials.
func (h *AdminUIHandler) TestSubtitles(w http.ResponseWriter, r *http.Request) {
	var req TestSubtitlesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")

	results := make([]subtitleProviderTestResult, 0, 3)

	if strings.TrimSpace(req.Username) != "" || strings.TrimSpace(req.Password) != "" {
		if strings.TrimSpace(req.Username) == "" || strings.TrimSpace(req.Password) == "" {
			results = append(results, subtitleProviderTestResult{
				Provider: "OpenSubtitles",
				Success:  false,
				Error:    "OpenSubtitles username and password are required",
			})
		} else {
			success, msg := testOpenSubtitlesCredentials(req.Username, req.Password)
			result := subtitleProviderTestResult{Provider: "OpenSubtitles", Success: success}
			if success {
				result.Message = msg
			} else {
				result.Error = msg
			}
			results = append(results, result)
		}
	}

	if strings.TrimSpace(req.SubDLAPIKey) != "" {
		success, msg := testSubDLAPIKey(req.SubDLAPIKey)
		result := subtitleProviderTestResult{Provider: "SubDL", Success: success}
		if success {
			result.Message = msg
		} else {
			result.Error = msg
		}
		results = append(results, result)
	}

	if strings.TrimSpace(req.SubSourceAPIKey) != "" {
		success, msg := testSubSourceAPIKey(req.SubSourceAPIKey)
		result := subtitleProviderTestResult{Provider: "SubSource", Success: success}
		if success {
			result.Message = msg
		} else {
			result.Error = msg
		}
		results = append(results, result)
	}

	if len(results) == 0 {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "No subtitle providers configured",
			"results": results,
		})
		return
	}

	success := true
	failures := make([]string, 0)
	successes := make([]string, 0)
	for _, result := range results {
		if result.Success {
			successes = append(successes, result.Provider)
			continue
		}
		success = false
		if result.Error != "" {
			failures = append(failures, fmt.Sprintf("%s: %s", result.Provider, result.Error))
		} else {
			failures = append(failures, result.Provider)
		}
	}
	if success {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": true,
			"message": fmt.Sprintf("Subtitle provider test successful: %s", strings.Join(successes, ", ")),
			"results": results,
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": false,
		"error":   strings.Join(failures, "; "),
		"results": results,
	})
}

// TestMetadataRequest represents a request to test metadata API keys
type TestMetadataRequest struct {
	TVDBApiKey   string `json:"tvdbApiKey"`
	TMDBApiKey   string `json:"tmdbApiKey"`
	AIProvider   string `json:"aiProvider"`
	AIApiKey     string `json:"aiApiKey"`
	AIBaseURL    string `json:"aiBaseUrl"`
	AIModel      string `json:"aiModel"`
	GeminiApiKey string `json:"geminiApiKey"`
}

func normalizeAdminAIProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "gemini", "google", "google-gemini":
		return "gemini"
	case "openai", "chatgpt", "gpt":
		return "openai"
	case "anthropic", "claude":
		return "anthropic"
	case "openrouter", "open-router":
		return "openrouter"
	case "nanogpt", "nano-gpt", "nano_gpt":
		return "nanogpt"
	case "linkapi", "link-api", "link_api":
		return "linkapi"
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}
