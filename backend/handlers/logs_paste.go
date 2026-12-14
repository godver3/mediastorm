package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

func (h *LogsHandler) tryPasteService(client *http.Client, service pasteService, content string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, service.url, strings.NewReader(content))
	if err != nil {
		return "", err
	}

	for key, value := range service.headers {
		req.Header.Set(key, value)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	result := strings.TrimSpace(string(body))

	// If service returns JSON with a key field, parse it
	if service.jsonKeyField != "" {
		var jsonResp map[string]interface{}
		if err := json.Unmarshal(body, &jsonResp); err != nil {
			return "", fmt.Errorf("failed to parse JSON response: %w", err)
		}

		key, ok := jsonResp[service.jsonKeyField].(string)
		if !ok {
			return "", fmt.Errorf("missing or invalid '%s' field in response", service.jsonKeyField)
		}

		return service.urlPrefix + key, nil
	}

	// Otherwise expect a direct URL response
	if !strings.HasPrefix(result, "http") {
		return "", fmt.Errorf("unexpected response: %s", result)
	}

	return result, nil
}

func (h *LogsHandler) respondError(w http.ResponseWriter, message string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(submitLogsResponse{Error: message})
}
