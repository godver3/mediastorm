package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"novastream/config"
	"novastream/internal/apiusage"

	"novastream/services/usenetengine"
)

func testUsenetEnginePathMapping(ctx context.Context, engine config.UsenetEngineSettings) (bool, string, error) {
	outputPath, label, err := latestCompletedUsenetEngineOutputPath(ctx, engine)
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(outputPath) == "" {
		return false, "no completed history item was available to validate WebDAV path prefix", nil
	}
	mappedURL, prefixMatched, err := mapUsenetEngineOutputPathForAdminTest(engine, outputPath)
	if err != nil {
		return false, "", err
	}
	if err := testUsenetEngineMappedWebDAVURL(ctx, engine, mappedURL); err != nil {
		if suggestion, ok := inferAdminWebDAVPathPrefixMessage(ctx, engine, outputPath); ok {
			return true, suggestion, nil
		}
		if label != "" {
			return false, "", fmt.Errorf("%s mapped to %s: %w", label, mappedURL, err)
		}
		return false, "", err
	}
	return true, adminPathMappingMessage(engine, outputPath, prefixMatched), nil
}

func testUsenetEngineWithNZB(ctx context.Context, engine config.UsenetEngineSettings, client usenetengine.Engine) (testUsenetEngineNZBResult, error) {
	if len(bigBuckBunnyTestNZB) == 0 {
		return testUsenetEngineNZBResult{}, fmt.Errorf("embedded test NZB is empty")
	}
	testFileName := "strmr-connection-test-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".nzb"
	submit, err := client.SubmitNZB(ctx, usenetengine.SubmitRequest{
		FileName: testFileName,
		NZB:      bigBuckBunnyTestNZB,
		Category: strings.TrimSpace(engine.Category),
		Priority: strings.TrimSpace(engine.Priority),
	})
	if err != nil {
		return testUsenetEngineNZBResult{}, fmt.Errorf("submit test NZB: %w", err)
	}
	jobID := strings.TrimSpace(submit.JobID)
	if jobID == "" {
		return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB submission did not return a job id")
	}
	defer cleanupUsenetEngineTestJob(context.Background(), engine, client, jobID)

	timeout := 90 * time.Second
	if engine.TimeoutSeconds > 0 {
		timeout = time.Duration(engine.TimeoutSeconds) * time.Second
	}
	if timeout > 3*time.Minute {
		timeout = 3 * time.Minute
	}
	pollInterval := 2 * time.Second
	if engine.PollIntervalSeconds > 0 {
		pollInterval = time.Duration(engine.PollIntervalSeconds) * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastStatus *usenetengine.JobStatus
	for {
		if strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
			if message, ok, err := testDecypharrAdminWebDAVFallback(ctx, engine, testFileName); ok || err != nil {
				if err != nil {
					return testUsenetEngineNZBResult{}, err
				}
				return message, nil
			}
		}
		status, err := client.Status(ctx, jobID)
		if err != nil {
			return testUsenetEngineNZBResult{}, fmt.Errorf("poll test NZB status: %w", err)
		}
		lastStatus = status
		if status != nil {
			switch status.Status {
			case usenetengine.StatusCompleted:
				outputPath := strings.TrimSpace(status.OutputPath)
				if outputPath == "" {
					return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB completed without an output path")
				}
				mappedURL, prefixMatched, err := mapUsenetEngineOutputPathForAdminTest(engine, outputPath)
				if err != nil {
					return testUsenetEngineNZBResult{}, err
				}
				if err := testUsenetEngineMappedWebDAVURL(ctx, engine, mappedURL); err != nil {
					if prefix, inferredURL, ok := inferAdminWebDAVPathPrefix(ctx, engine, outputPath); ok {
						message := fmt.Sprintf("completed path matched WebDAV after stripping inferred Completed Path Prefix %q; save this value if playback still maps completed paths incorrectly (%s)", prefix, inferredURL)
						return testUsenetEngineNZBResult{
							Message:     combineAdminTestMessages(message, "test artifact remains available for optional cleanup"),
							ArtifactURL: inferredURL,
						}, nil
					}
					return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB completed path mapped to %s: %w", mappedURL, err)
				}
				return testUsenetEngineNZBResult{
					Message:     combineAdminTestMessages(adminPathMappingMessage(engine, outputPath, prefixMatched), "test artifact remains available for optional cleanup"),
					ArtifactURL: mappedURL,
				}, nil
			case usenetengine.StatusFailed:
				errMsg := strings.TrimSpace(status.Error)
				if errMsg == "" {
					errMsg = strings.TrimSpace(status.RawStatus)
				}
				if errMsg == "" {
					errMsg = "external engine reported failure"
				}
				return testUsenetEngineNZBResult{}, fmt.Errorf("test NZB failed: %s", errMsg)
			}
		}
		if time.Now().After(deadline) {
			if lastStatus != nil {
				return testUsenetEngineNZBResult{}, fmt.Errorf("timed out waiting for test NZB completion; last status=%s progress=%.1f%%", lastStatus.Status, lastStatus.Progress)
			}
			return testUsenetEngineNZBResult{}, fmt.Errorf("timed out waiting for test NZB completion")
		}
		select {
		case <-ctx.Done():
			return testUsenetEngineNZBResult{}, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func testDecypharrAdminWebDAVFallback(ctx context.Context, engine config.UsenetEngineSettings, testFileName string) (testUsenetEngineNZBResult, bool, error) {
	baseName := strings.TrimSuffix(path.Base(strings.TrimSpace(testFileName)), path.Ext(strings.TrimSpace(testFileName)))
	if baseName == "" {
		return testUsenetEngineNZBResult{}, false, nil
	}
	candidates := []string{
		baseName,
		path.Join("nzbs", baseName),
		path.Join("__all__", baseName),
	}
	if category := usenetEngineCategoryForAdminTest(engine); category != "" {
		candidates = append(candidates, path.Join(category, baseName))
	}
	if prefix := strings.TrimSpace(engine.Config["webdavPathPrefix"]); prefix != "" {
		candidates = append(candidates, path.Join(prefix, "downloads", baseName))
	} else {
		candidates = append(candidates, path.Join("/mnt/decypharr/downloads", baseName))
	}

	for _, outputPath := range candidates {
		mappedURL, prefixMatched, err := mapUsenetEngineOutputPathForAdminTest(engine, outputPath)
		if err != nil {
			continue
		}
		if err := testUsenetEngineMappedWebDAVURL(ctx, engine, mappedURL); err != nil {
			continue
		}
		message := adminPathMappingMessage(engine, outputPath, prefixMatched)
		if message == "" {
			message = "completed path verified via Decypharr WebDAV fallback"
		} else {
			message += "; completed path verified via Decypharr WebDAV fallback"
		}
		return testUsenetEngineNZBResult{
			Message:     combineAdminTestMessages(message, "test artifact remains available for optional cleanup"),
			ArtifactURL: mappedURL,
		}, true, nil
	}
	return testUsenetEngineNZBResult{}, false, nil
}

func adminPathMappingMessage(engine config.UsenetEngineSettings, outputPath string, prefixMatched bool) string {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" {
		return ""
	}
	if prefixMatched {
		return "completed path matched webdavPathPrefix"
	}
	if strings.HasPrefix(outputPath, "http://") || strings.HasPrefix(outputPath, "https://") {
		return "completed path was an absolute URL; webdavPathPrefix was not used"
	}
	if !strings.HasPrefix(outputPath, "/") {
		location := strings.Trim(path.Dir(strings.Trim(outputPath, "/")), ".")
		location = strings.Trim(location, "/")
		if location != "" && location != "/" {
			return fmt.Sprintf("completed path is WebDAV-relative under %q; webdavPathPrefix was not used", location)
		}
		return "completed path is WebDAV-relative; webdavPathPrefix was not used"
	}
	return "completed path mapped to WebDAV without using webdavPathPrefix"
}

func inferAdminWebDAVPathPrefixMessage(ctx context.Context, engine config.UsenetEngineSettings, outputPath string) (string, bool) {
	prefix, mappedURL, ok := inferAdminWebDAVPathPrefix(ctx, engine, outputPath)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("completed path matched WebDAV after stripping inferred Completed Path Prefix %q; save this value if playback still maps completed paths incorrectly (%s)", prefix, mappedURL), true
}

func inferAdminWebDAVPathPrefix(ctx context.Context, engine config.UsenetEngineSettings, outputPath string) (string, string, bool) {
	outputPath = strings.TrimSpace(outputPath)
	if outputPath == "" || !strings.HasPrefix(outputPath, "/") {
		return "", "", false
	}
	rootEntries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil || len(rootEntries) == 0 {
		return "", "", false
	}
	parts := splitAdminPathParts(outputPath)
	if len(parts) < 2 {
		return "", "", false
	}
	for _, entry := range rootEntries {
		name := strings.Trim(strings.TrimSpace(entry.Name), "/")
		if name == "" {
			continue
		}
		for idx, part := range parts {
			if !strings.EqualFold(part, name) || idx == 0 {
				continue
			}
			prefix := "/" + strings.Join(parts[:idx], "/")
			candidateEngine := engine
			if candidateEngine.Config == nil {
				candidateEngine.Config = map[string]string{}
			} else {
				copied := make(map[string]string, len(candidateEngine.Config)+1)
				for key, value := range candidateEngine.Config {
					copied[key] = value
				}
				candidateEngine.Config = copied
			}
			candidateEngine.Config["webdavPathPrefix"] = prefix
			mappedURL, _, mapErr := mapUsenetEngineOutputPathForAdminTest(candidateEngine, outputPath)
			if mapErr != nil {
				continue
			}
			if testErr := testUsenetEngineMappedWebDAVURL(ctx, candidateEngine, mappedURL); testErr == nil {
				return prefix, mappedURL, true
			}
		}
	}
	return "", "", false
}

func splitAdminPathParts(value string) []string {
	raw := strings.Split(strings.Trim(value, "/"), "/")
	parts := make([]string, 0, len(raw))
	for _, part := range raw {
		part = strings.TrimSpace(part)
		if part != "" {
			parts = append(parts, part)
		}
	}
	return parts
}

func combineAdminTestMessages(values ...string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			parts = append(parts, strings.TrimSpace(value))
		}
	}
	return strings.Join(parts, "; ")
}

func cleanupUsenetEngineTestJob(ctx context.Context, engine config.UsenetEngineSettings, client usenetengine.Engine, jobID string) {
	cleanupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_ = client.Delete(cleanupCtx, jobID)
	_ = deleteUsenetEngineHistoryJob(cleanupCtx, engine, jobID)
}

func deleteUsenetEngineHistoryJob(ctx context.Context, engine config.UsenetEngineSettings, jobID string) error {
	apiURL, err := usenetEngineAPIURL(engine, "history", url.Values{
		"name":    []string{"delete"},
		"nzo_ids": []string{jobID},
		"value":   []string{jobID},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, nil)
	if err != nil {
		return fmt.Errorf("build history cleanup request: %w", err)
	}
	applyUsenetEngineAPIAuth(req, engine)
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine", "history cleanup", req)
	if err != nil {
		return fmt.Errorf("send history cleanup request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("history cleanup returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func latestCompletedUsenetEngineOutputPath(ctx context.Context, engine config.UsenetEngineSettings) (string, string, error) {
	apiURL, err := usenetEngineAPIURL(engine, "history", url.Values{"limit": []string{"20"}})
	if err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("build history request: %w", err)
	}
	applyUsenetEngineAPIAuth(req, engine)
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine", "history", req)
	if err != nil {
		return "", "", fmt.Errorf("send history request: %w", err)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return "", "", fmt.Errorf("read history response: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("history returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var parsed usenetEngineHistoryResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", "", fmt.Errorf("parse history response: %w", err)
	}
	for _, slot := range parsed.History.Slots {
		if !strings.EqualFold(strings.TrimSpace(slot.Status), "completed") {
			continue
		}
		outputPath := firstNonEmptyString(slot.StoragePath, slot.Storage, slot.Path)
		if outputPath == "" {
			continue
		}
		label := firstNonEmptyString(slot.NZBName, slot.Name, slot.Category, slot.Cat)
		return outputPath, label, nil
	}
	return "", "", nil
}

func usenetEngineAPIURL(engine config.UsenetEngineSettings, mode string, extra url.Values) (string, error) {
	baseURL, apiPath := splitAdminUsenetEngineAPIEndpoint(engine)
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse baseUrl: %w", err)
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + strings.TrimLeft(apiPath, "/")
	q := base.Query()
	q.Set("mode", mode)
	q.Set("output", "json")
	if strings.TrimSpace(engine.APIKey) != "" {
		q.Set("apikey", strings.TrimSpace(engine.APIKey))
	}
	if strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
		if strings.TrimSpace(engine.Username) != "" {
			q.Set("ma_username", strings.TrimSpace(engine.Username))
		}
		if strings.TrimSpace(engine.Password) != "" {
			q.Set("ma_password", strings.TrimSpace(engine.Password))
		}
	}
	for key, values := range extra {
		for _, value := range values {
			q.Add(key, value)
		}
	}
	base.RawQuery = q.Encode()
	return base.String(), nil
}

func splitAdminUsenetEngineAPIEndpoint(engine config.UsenetEngineSettings) (string, string) {
	baseURL := strings.TrimSpace(engine.BaseURL)
	apiPath := strings.TrimSpace(engine.APIPath)
	if apiPath == "" {
		if strings.EqualFold(strings.TrimSpace(engine.Type), "altmount") || strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
			apiPath = "/sabnzbd/api"
		} else {
			apiPath = "/api"
		}
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return baseURL, apiPath
	}
	pathValue := strings.TrimRight(parsed.Path, "/")
	candidates := []string{apiPath, "/sabnzbd/api", "/api"}
	seen := map[string]bool{}
	for _, candidate := range candidates {
		candidate = strings.TrimRight(strings.TrimSpace(candidate), "/")
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		if pathValue == candidate || strings.HasSuffix(pathValue, candidate) {
			rootPath := strings.TrimRight(strings.TrimSuffix(pathValue, candidate), "/")
			parsed.Path = rootPath
			parsed.RawQuery = ""
			parsed.Fragment = ""
			return strings.TrimRight(parsed.String(), "/"), candidate
		}
	}
	return baseURL, apiPath
}
