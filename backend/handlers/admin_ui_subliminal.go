package handlers

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"novastream/internal/runtimepaths"
)

// testOpenSubtitlesSubliminal tests credentials using the subliminal Python library
// This is the same library used for actual subtitle searches
func testOpenSubtitlesSubliminal(username, password string) (bool, string) {
	pythonPath, err := runtimepaths.Python()
	if err != nil {
		return false, fmt.Sprintf("Python runtime unavailable: %v", err)
	}

	// Python script to test OpenSubtitles login using subliminal
	// Reads credentials from stdin to avoid exposing them in process listings
	script := `
import sys
import json
from subliminal import region
from subliminal.providers.opensubtitlescom import OpenSubtitlesComProvider

region.configure('dogpile.cache.memory')

try:
    params = json.loads(sys.stdin.read())
    provider = OpenSubtitlesComProvider(username=params['username'], password=params['password'])
    provider.initialize()
    try:
        # user_infos requires auth, so this performs the REST login.
        infos = provider.user_infos() or {}
    finally:
        provider.terminate()
    data = infos.get('data') or {}
    remaining = data.get('remaining_downloads')
    message = "OpenSubtitles.com login successful"
    if remaining is not None:
        message += " (%s downloads remaining today)" % remaining
    print(json.dumps({"success": True, "message": message}))
except Exception as e:
    error_msg = str(e)
    if "Unauthorized" in error_msg or "401" in error_msg or "authenticate" in error_msg:
        error_msg = "Invalid OpenSubtitles.com username or password"
    print(json.dumps({"success": False, "error": error_msg}))
`

	paramsJSON, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})

	cmd := exec.Command(pythonPath, "-c", script)
	cmd.Stdin = strings.NewReader(string(paramsJSON))
	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return false, string(exitErr.Stderr)
		}
		return false, err.Error()
	}

	var result struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return false, "Failed to parse response"
	}

	if result.Success {
		return true, result.Message
	}
	return false, result.Error
}
