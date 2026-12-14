package handlers

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"novastream/config"

	"novastream/services/usenetengine"
)

// TestUsenetProvider tests a usenet provider by connecting to the NNTP server
func (h *AdminUIHandler) TestUsenetProvider(w http.ResponseWriter, r *http.Request) {
	var req TestUsenetProviderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if req.Host == "" {
		http.Error(w, "Host is required", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	// Connect to the NNTP server
	addr := fmt.Sprintf("%s:%d", req.Host, req.Port)
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Connection failed: %v", err),
		})
		return
	}
	defer conn.Close()

	// Handle SSL if needed
	if req.SSL {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: req.Host})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("TLS handshake failed: %v", err),
			})
			return
		}
		conn = tlsConn
	}

	// Set deadline for reading
	conn.SetDeadline(time.Now().Add(10 * time.Second))

	// Read greeting
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Failed to read greeting: %v", err),
		})
		return
	}

	// Check for valid NNTP greeting (200 or 201)
	if !strings.HasPrefix(line, "200") && !strings.HasPrefix(line, "201") {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Unexpected greeting: %s", strings.TrimSpace(line)),
		})
		return
	}

	// Try to authenticate if credentials provided
	if req.Username != "" {
		// Send AUTHINFO USER
		fmt.Fprintf(conn, "AUTHINFO USER %s\r\n", req.Username)
		line, err = reader.ReadString('\n')
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Auth failed: %v", err),
			})
			return
		}

		// Check if password is required (381) or auth succeeded (281)
		if strings.HasPrefix(line, "381") {
			// Send password
			fmt.Fprintf(conn, "AUTHINFO PASS %s\r\n", req.Password)
			line, err = reader.ReadString('\n')
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]interface{}{
					"success": false,
					"error":   fmt.Sprintf("Password auth failed: %v", err),
				})
				return
			}
		}

		if !strings.HasPrefix(line, "281") && !strings.HasPrefix(line, "200") {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Authentication rejected: %s", strings.TrimSpace(line)),
			})
			return
		}
	}

	// Send QUIT
	fmt.Fprintf(conn, "QUIT\r\n")

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "NNTP connection successful, authentication passed",
	})
}

// TestUsenetEngine tests a SAB-compatible external usenet engine control API.
func (h *AdminUIHandler) TestUsenetEngine(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req TestUsenetEngineRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Invalid request body",
		})
		return
	}

	if strings.TrimSpace(req.BaseURL) == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Base URL is required",
		})
		return
	}
	if strings.TrimSpace(req.WebDAVBaseURL) == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "WebDAV Base URL is required",
		})
		return
	}

	if req.Config == nil {
		req.Config = map[string]string{}
	}

	testMode := strings.ToLower(strings.TrimSpace(req.TestMode))
	if testMode == "" {
		testMode = "full"
	}
	if testMode != "basic" && testMode != "full" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "testMode must be basic or full",
		})
		return
	}

	testTimeout := 15 * time.Second
	if testMode == "full" {
		testTimeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), testTimeout)
	defer cancel()

	engineSettings := config.UsenetEngineSettings{
		Name:                req.Name,
		Type:                req.Type,
		BaseURL:             req.BaseURL,
		APIPath:             req.APIPath,
		APIKey:              req.APIKey,
		Username:            req.Username,
		Password:            req.Password,
		WebDAVBaseURL:       req.WebDAVBaseURL,
		WebDAVUsername:      req.WebDAVUsername,
		WebDAVPassword:      req.WebDAVPassword,
		Category:            req.Category,
		Priority:            req.Priority,
		PollIntervalSeconds: req.PollInterval,
		TimeoutSeconds:      req.Timeout,
		Config:              req.Config,
	}
	engine, err := usenetengine.NewFromSettings(engineSettings, &http.Client{Timeout: 12 * time.Second})
	if err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("Configuration failed: %v", err),
		})
		return
	}

	testJobID := usenetEngineStatusProbeJobID(engineSettings)
	if _, err := engine.Status(ctx, testJobID); err != nil {
		if hint := decypharrAuthHint(engineSettings, err); hint != "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   hint,
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("SAB-compatible API check failed: %v", err),
		})
		return
	}
	// The built-in mediastorm engine server has no categories and does not
	// implement SAB's get_config, so there is nothing to validate there.
	isMediastormEngine := strings.EqualFold(strings.TrimSpace(engineSettings.Type), "mediastorm")
	var remoteConfig *usenetEngineRemoteConfigResponse
	if !isMediastormEngine {
		remoteConfig, err = getUsenetEngineRemoteConfig(ctx, engineSettings)
	}
	if err != nil {
		if hint := decypharrAuthHint(engineSettings, err); hint != "" {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   hint,
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("SAB-compatible config check failed: %v", err),
		})
		return
	}
	categoryValidationMessage := ""
	if err := validateUsenetEngineRemoteConfig(engineSettings, remoteConfig); err != nil {
		if strings.EqualFold(strings.TrimSpace(engineSettings.Type), "decypharr") {
			if explanation, explainErr := explainUsenetEngineRemoteConfigMismatch(ctx, engineSettings); explainErr == nil && explanation != "" {
				categoryValidationMessage = explanation
			} else {
				categoryValidationMessage = fmt.Sprintf("Decypharr did not advertise category %q through the SAB-compatible config API; continuing because Decypharr accepts categories during submission and playback discovers completed NZBs under the WebDAV nzbs folder.", usenetEngineCategoryForAdminTest(engineSettings))
			}
		} else {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("SAB-compatible config check failed: %v", err),
			})
			return
		}
	}
	if err := testUsenetEngineWebDAV(ctx, engineSettings); err != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("WebDAV check failed: %v", err),
		})
		return
	}
	webDAVSampleMessage := sampleAdminWebDAVRootMessage(ctx, engineSettings)
	categoryLocationMessage := categoryValidationMessage
	if categoryLocationMessage == "" {
		categoryLocationMessage, _ = discoverUsenetEngineWebDAVCategory(ctx, engineSettings)
	}
	pathMappingVerified := false
	pathMappingMessage := categoryLocationMessage
	cleanupArtifactURL := ""
	if testMode == "full" {
		var err error
		var fullResult testUsenetEngineNZBResult
		fullResult, err = testUsenetEngineWithNZB(ctx, engineSettings, engine)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("Test NZB validation failed: %v", err),
			})
			return
		}
		pathMappingMessage = combineAdminTestMessages(pathMappingMessage, fullResult.Message)
		cleanupArtifactURL = fullResult.ArtifactURL
		pathMappingVerified = true
	} else {
		var err error
		var historyMappingMessage string
		pathMappingVerified, historyMappingMessage, err = testUsenetEnginePathMapping(ctx, engineSettings)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   fmt.Sprintf("WebDAV path mapping check failed: %v", err),
			})
			return
		}
		pathMappingMessage = combineAdminTestMessages(pathMappingMessage, historyMappingMessage)
	}

	message := "SAB-compatible API and WebDAV are reachable"
	if pathMappingVerified {
		message = "SAB-compatible API, WebDAV, and completed-path mapping are valid"
	}
	if pathMappingMessage != "" {
		message += "; " + pathMappingMessage
	}
	if webDAVSampleMessage != "" {
		message += "; " + webDAVSampleMessage
	}
	response := map[string]interface{}{
		"success": true,
		"message": message,
	}
	if cleanupArtifactURL != "" {
		response["cleanup"] = map[string]interface{}{
			"available":    true,
			"artifactUrl":  cleanupArtifactURL,
			"description":  "The test artifact was verified on WebDAV and can be deleted.",
			"buttonLabel":  "Attempt Delete",
			"successText":  "Test artifact deleted from WebDAV",
			"endpointPath": "/admin/api/test/usenet-engine/delete-artifact",
		}
	}
	json.NewEncoder(w).Encode(response)
}

func (h *AdminUIHandler) DeleteUsenetEngineTestArtifact(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	var req TestUsenetEngineRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Invalid request body",
		})
		return
	}
	engineSettings := config.UsenetEngineSettings{
		Name:           req.Name,
		Type:           req.Type,
		BaseURL:        req.BaseURL,
		APIPath:        req.APIPath,
		APIKey:         req.APIKey,
		Username:       req.Username,
		Password:       req.Password,
		WebDAVBaseURL:  req.WebDAVBaseURL,
		WebDAVUsername: req.WebDAVUsername,
		WebDAVPassword: req.WebDAVPassword,
		Category:       req.Category,
		Priority:       req.Priority,
		Config:         req.Config,
	}
	artifactURL := strings.TrimSpace(req.ArtifactURL)
	if artifactURL == "" {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "artifactUrl is required",
		})
		return
	}
	if err := validateUsenetEngineCleanupArtifactURL(engineSettings, artifactURL); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := deleteUsenetEngineMappedWebDAVURL(ctx, engineSettings, artifactURL); err != nil {
		if isDecypharrWebDAVDeleteUnsupported(engineSettings, err) {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"success": true,
				"message": "Decypharr does not support WebDAV delete for this test artifact; leaving it in place is expected.",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   fmt.Sprintf("WebDAV delete failed: %v", err),
		})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Test artifact deleted from WebDAV",
	})
}

func isDecypharrWebDAVDeleteUnsupported(engine config.UsenetEngineSettings, err error) bool {
	if err == nil || !strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "WebDAV delete returned HTTP 500") ||
		strings.Contains(message, "WebDAV delete returned HTTP 405") ||
		strings.Contains(message, "WebDAV delete returned HTTP 501")
}
