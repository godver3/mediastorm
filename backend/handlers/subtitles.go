package handlers

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"strings"

	"novastream/config"
	"novastream/internal/requestsecurity"
	"novastream/internal/runtimepaths"
	"novastream/models"
	resultfilter "novastream/utils/filter"
)

// SubtitlesHandler handles subtitle search and download requests
type SubtitlesHandler struct {
	configManager      *config.Manager
	translationManager *subtitleTranslationManager
	downloadCache      *subtitleDownloadCache
	downloadRunner     func(SubtitleDownloadParams) ([]byte, error)
}

// NewSubtitlesHandler creates a new SubtitlesHandler
func NewSubtitlesHandler() *SubtitlesHandler {
	return &SubtitlesHandler{
		translationManager: newSubtitleTranslationManager("", newGoogleUnofficialTranslator()),
		downloadCache:      newSubtitleDownloadCache(defaultSubtitleDownloadCacheTTL, defaultSubtitleDownloadCacheMaxEntries),
	}
}

// NewSubtitlesHandlerWithConfig creates a new SubtitlesHandler with config manager
func NewSubtitlesHandlerWithConfig(configManager *config.Manager) *SubtitlesHandler {
	return &SubtitlesHandler{
		configManager:      configManager,
		translationManager: newSubtitleTranslationManager("", newGoogleUnofficialTranslator()),
		downloadCache:      newSubtitleDownloadCache(defaultSubtitleDownloadCacheTTL, defaultSubtitleDownloadCacheMaxEntries),
	}
}

// getSubtitleScriptPaths returns paths to the subtitle Python scripts
func getSubtitleScriptPaths(scriptName string) (scriptPath, pythonPath string, err error) {
	pythonPath, err = runtimepaths.Python()
	if err != nil {
		return "", "", err
	}
	scriptPath, err = runtimepaths.PythonScript(scriptName)
	if err != nil {
		return "", "", err
	}
	return scriptPath, pythonPath, nil
}

// SubtitleSearchParams represents the search parameters
type SubtitleSearchParams struct {
	ImdbID                string `json:"imdb_id"`
	Title                 string `json:"title"`
	ReleaseName           string `json:"release_name,omitempty"`
	Year                  *int   `json:"year,omitempty"`
	Season                *int   `json:"season,omitempty"`
	Episode               *int   `json:"episode,omitempty"`
	Language              string `json:"language"`
	OpenSubtitlesUsername string `json:"opensubtitles_username,omitempty"`
	OpenSubtitlesPassword string `json:"opensubtitles_password,omitempty"`
	SubDLAPIKey           string `json:"subdl_api_key,omitempty"`
	SubSourceAPIKey       string `json:"subsource_api_key,omitempty"`
}

// SubtitleResult represents a single subtitle search result
type SubtitleResult struct {
	ID              string `json:"id"`
	Provider        string `json:"provider"`
	Language        string `json:"language"`
	Release         string `json:"release"`
	Downloads       int    `json:"downloads"`
	HearingImpaired bool   `json:"hearing_impaired"`
	PageLink        string `json:"page_link"`
}

// Search searches for subtitles using subliminal
func (h *SubtitlesHandler) Search(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	q := r.URL.Query()
	imdbID := q.Get("imdbId")
	title := q.Get("title")
	releaseName := q.Get("releaseName")
	language := q.Get("language")
	if language == "" {
		language = "en"
	}

	params := SubtitleSearchParams{
		ImdbID:      imdbID,
		Title:       title,
		ReleaseName: releaseName,
		Language:    language,
	}

	// Load OpenSubtitles credentials from config if available
	if h.configManager != nil {
		if settings, err := h.configManager.Load(); err == nil {
			params.OpenSubtitlesUsername = settings.Subtitles.OpenSubtitlesUsername
			params.OpenSubtitlesPassword = settings.Subtitles.OpenSubtitlesPassword
			params.SubDLAPIKey = settings.Subtitles.SubDLAPIKey
			params.SubSourceAPIKey = settings.Subtitles.SubSourceAPIKey
		}
	}

	// Parse year, season and episode if provided
	if yearStr := q.Get("year"); yearStr != "" {
		var year int
		fmt.Sscanf(yearStr, "%d", &year)
		params.Year = &year
	}
	if seasonStr := q.Get("season"); seasonStr != "" {
		var season int
		fmt.Sscanf(seasonStr, "%d", &season)
		params.Season = &season
	}
	if episodeStr := q.Get("episode"); episodeStr != "" {
		var episode int
		fmt.Sscanf(episodeStr, "%d", &episode)
		params.Episode = &episode
	}

	// Convert params to JSON for Python script
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	scriptPath, pythonPath, err := getSubtitleScriptPaths("search_subtitles.py")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Pass params via stdin to avoid exposing credentials in process listings
	cmd := exec.Command(pythonPath, scriptPath)
	cmd.Stdin = strings.NewReader(string(paramsJSON))
	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			log.Printf("[subtitles] Search script error: %s", string(exitErr.Stderr))
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": "subtitle search failed"})
			return
		}
		log.Printf("[subtitles] Search exec error: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "subtitle search failed"})
		return
	}

	var results []SubtitleResult
	if err := json.Unmarshal(output, &results); err != nil {
		// Preserve provider/script error payloads as-is.
		w.Write(output)
		return
	}

	results = filterSubtitleResults(results, params)
	if err := json.NewEncoder(w).Encode(results); err != nil {
		log.Printf("[subtitles] Search response encode error: %v", err)
	}
}

func filterSubtitleResults(results []SubtitleResult, params SubtitleSearchParams) []SubtitleResult {
	expectedTitle := strings.TrimSpace(params.Title)
	if expectedTitle == "" || len(results) == 0 {
		return results
	}

	nzbResults := make([]models.NZBResult, 0, len(results))
	for i, result := range results {
		release := strings.TrimSpace(result.Release)
		if release == "" {
			release = expectedTitle
		}
		nzbResults = append(nzbResults, models.NZBResult{
			Title: release,
			GUID:  fmt.Sprintf("%d", i),
		})
	}

	expectedYear := 0
	if params.Year != nil {
		expectedYear = *params.Year
	}
	targetSeason := 0
	if params.Season != nil {
		targetSeason = *params.Season
	}
	targetEpisode := 0
	if params.Episode != nil {
		targetEpisode = *params.Episode
	}

	detailed := resultfilter.ResultsWithDetails(nzbResults, resultfilter.Options{
		ExpectedTitle: expectedTitle,
		ExpectedYear:  expectedYear,
		IsMovie:       params.Season == nil && params.Episode == nil,
		TargetSeason:  targetSeason,
		TargetEpisode: targetEpisode,
	})

	filtered := make([]SubtitleResult, 0, len(results))
	for _, detail := range detailed {
		if !detail.Passed {
			log.Printf("[subtitles] Filtering subtitle release %q: %s", detail.Result.Title, detail.RejectReason)
			continue
		}
		var idx int
		if _, err := fmt.Sscanf(detail.Result.GUID, "%d", &idx); err != nil || idx < 0 || idx >= len(results) {
			continue
		}
		filtered = append(filtered, results[idx])
	}

	return filtered
}

// SubtitleDownloadParams represents the download parameters
type SubtitleDownloadParams struct {
	ImdbID                string `json:"imdb_id"`
	Title                 string `json:"title"`
	Year                  *int   `json:"year,omitempty"`
	Season                *int   `json:"season,omitempty"`
	Episode               *int   `json:"episode,omitempty"`
	Language              string `json:"language"`
	SubtitleID            string `json:"subtitle_id"`
	Provider              string `json:"provider"`
	OpenSubtitlesUsername string `json:"opensubtitles_username,omitempty"`
	OpenSubtitlesPassword string `json:"opensubtitles_password,omitempty"`
	SubDLAPIKey           string `json:"subdl_api_key,omitempty"`
	SubSourceAPIKey       string `json:"subsource_api_key,omitempty"`
}

// Download downloads a specific subtitle and returns VTT content
func (h *SubtitlesHandler) Download(w http.ResponseWriter, r *http.Request) {
	log.Printf("[subtitles] download request path=%s", r.URL.Path)
	q := r.URL.Query()
	subtitleID := q.Get("subtitleId")
	provider := q.Get("provider")
	imdbID := q.Get("imdbId")
	title := q.Get("title")
	language := q.Get("language")
	if language == "" {
		language = "en"
	}
	log.Printf("[subtitles] Download params: subtitleID=%s provider=%s imdbID=%s title=%s language=%s", subtitleID, provider, imdbID, title, language)

	if subtitleID == "" || provider == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "subtitleId and provider are required"})
		return
	}

	params := SubtitleDownloadParams{
		ImdbID:     imdbID,
		Title:      title,
		Language:   language,
		SubtitleID: subtitleID,
		Provider:   provider,
	}

	// Load OpenSubtitles credentials from config if available
	if h.configManager != nil {
		if settings, err := h.configManager.Load(); err == nil {
			params.OpenSubtitlesUsername = settings.Subtitles.OpenSubtitlesUsername
			params.OpenSubtitlesPassword = settings.Subtitles.OpenSubtitlesPassword
			params.SubDLAPIKey = settings.Subtitles.SubDLAPIKey
			params.SubSourceAPIKey = settings.Subtitles.SubSourceAPIKey
		}
	}

	// Parse year, season and episode if provided
	if yearStr := q.Get("year"); yearStr != "" {
		var year int
		fmt.Sscanf(yearStr, "%d", &year)
		params.Year = &year
	}
	if seasonStr := q.Get("season"); seasonStr != "" {
		var season int
		fmt.Sscanf(seasonStr, "%d", &season)
		params.Season = &season
	}
	if episodeStr := q.Get("episode"); episodeStr != "" {
		var episode int
		fmt.Sscanf(episodeStr, "%d", &episode)
		params.Episode = &episode
	}

	cacheKey := subtitleDownloadCacheKey(params)
	cacheKeyForLog := cacheKey[:12]
	if output, ok := h.downloadCache.get(cacheKey); ok {
		log.Printf("[subtitles] download cache HIT key=%s bytes=%d", cacheKeyForLog, len(output))
		writeSubtitleDownloadResponse(w, output)
		return
	}

	result, err, shared := h.downloadCache.flights.Do(cacheKey, func() (interface{}, error) {
		// A previous flight may have populated the cache between the initial lookup
		// and this callback acquiring the singleflight slot.
		if output, ok := h.downloadCache.get(cacheKey); ok {
			return output, nil
		}

		runner := h.downloadRunner
		if runner == nil {
			runner = runSubtitleDownloadScript
		}
		output, runErr := runner(params)
		if runErr != nil {
			return nil, runErr
		}
		if isCacheableSubtitleVTT(output) {
			h.downloadCache.set(cacheKey, output)
			log.Printf("[subtitles] download cache STORE key=%s bytes=%d", cacheKeyForLog, len(output))
		} else {
			log.Printf("[subtitles] download cache SKIP key=%s reason=non-vtt bytes=%d", cacheKeyForLog, len(output))
		}
		return output, nil
	})
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		if exitErr, ok := err.(*exec.ExitError); ok {
			log.Printf("[subtitles] Python script error: %s", string(exitErr.Stderr))
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": "subtitle download failed"})
			return
		}
		log.Printf("[subtitles] Python script exec error: %v", err)
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": "subtitle download failed"})
		return
	}

	output := result.([]byte)
	if shared {
		log.Printf("[subtitles] download singleflight shared key=%s bytes=%d", cacheKeyForLog, len(output))
	}
	log.Printf("[subtitles] Python script output: %d bytes", len(output))
	writeSubtitleDownloadResponse(w, output)
}

func runSubtitleDownloadScript(params SubtitleDownloadParams) ([]byte, error) {
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}

	scriptPath, pythonPath, err := getSubtitleScriptPaths("download_subtitle.py")
	if err != nil {
		return nil, err
	}

	log.Printf("[subtitles] Running Python script: %s", scriptPath)
	cmd := exec.Command(pythonPath, scriptPath)
	cmd.Stdin = strings.NewReader(string(paramsJSON))
	return cmd.Output()
}

func writeSubtitleDownloadResponse(w http.ResponseWriter, output []byte) {
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	_, _ = w.Write(output)
}

// Translate proxies and translates a VTT subtitle into a target language.
// This is used to translate embedded English subtitles before online search fallback.
func (h *SubtitlesHandler) Translate(w http.ResponseWriter, r *http.Request) {
	log.Printf("[subtitles] translate request path=%s", r.URL.Path)
	if !h.translationEnabled() {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "translated subtitles are disabled",
		})
		return
	}
	q := r.URL.Query()
	sourceURL := strings.TrimSpace(q.Get("sourceUrl"))
	rawTargetLanguage := strings.TrimSpace(q.Get("targetLanguage"))
	rawSourceLanguage := strings.TrimSpace(q.Get("sourceLanguage"))
	userID := strings.TrimSpace(q.Get("userId"))

	if sourceURL == "" || rawTargetLanguage == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "sourceUrl and targetLanguage are required",
		})
		return
	}
	if rawSourceLanguage == "" {
		rawSourceLanguage = "en"
	}

	sourceLanguage := normalizeTranslationLanguageCode(rawSourceLanguage)
	if sourceLanguage == "" {
		sourceLanguage = "auto"
	}
	targetLanguage := normalizeTranslationLanguageCode(rawTargetLanguage)
	if targetLanguage == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "unsupported targetLanguage",
		})
		return
	}

	resolvedSourceURL, err := h.resolveSubtitleSourceURL(r, sourceURL)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	authToken := strings.TrimSpace(r.URL.Query().Get("token"))
	if authHeader == "" && authToken != "" {
		// Preserve auth when the caller used token query auth instead of Authorization header.
		resolvedSourceURL = appendTokenQuery(resolvedSourceURL, authToken)
	}
	translated, err := h.translationManager.TranslateVTTFromURL(
		r.Context(),
		resolvedSourceURL,
		userID,
		sourceLanguage,
		targetLanguage,
		authHeader,
	)
	if err != nil {
		log.Printf("[subtitles] translation failed source=%q from=%q (%q) to=%q (%q) err=%v", requestsecurity.URLForLog(resolvedSourceURL), rawSourceLanguage, sourceLanguage, rawTargetLanguage, targetLanguage, err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "subtitle translation failed"})
		return
	}

	log.Printf("[subtitles] translate response: %d bytes, source=%q from=%q (%q) to=%q (%q)", len(translated), requestsecurity.URLForLog(resolvedSourceURL), rawSourceLanguage, sourceLanguage, rawTargetLanguage, targetLanguage)
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Write(translated)
}
