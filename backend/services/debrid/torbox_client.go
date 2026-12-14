package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"novastream/internal/urlredact"
)

// TorboxClient handles API interactions with Torbox service.
// It implements the Provider interface.
type TorboxClient struct {
	apiKey         string
	httpClient     *http.Client
	baseURL        string
	autoClearQueue bool // If true, auto-clear downloading torrents when hitting active limit
}

// Ensure TorboxClient implements Provider and Configurable interfaces.
var _ Provider = (*TorboxClient)(nil)
var _ Configurable = (*TorboxClient)(nil)

// NewTorboxClient creates a new Torbox API client.
func NewTorboxClient(apiKey string) *TorboxClient {
	return &TorboxClient{
		apiKey:     strings.TrimSpace(apiKey),
		httpClient: newProviderAPIClient(nil, "TorBox"),
		baseURL:    "https://api.torbox.app/v1/api",
	}
}

// Name returns the provider identifier.
func (c *TorboxClient) Name() string {
	return "torbox"
}

// Configure sets provider-specific options from a config map.
func (c *TorboxClient) Configure(config map[string]string) {
	if config == nil {
		return
	}
	if val, ok := config["autoClearQueue"]; ok {
		c.autoClearQueue = val == "true" || val == "1"
	}
}

func init() {
	RegisterProvider("torbox", func(apiKey string) Provider {
		return NewTorboxClient(apiKey)
	})
}

// torboxResponse is the generic API response wrapper.
type torboxResponse[T any] struct {
	Success bool   `json:"success"`
	Data    T      `json:"data,omitempty"`
	Detail  string `json:"detail"`
	Error   string `json:"error,omitempty"`
}

// torboxCreateTorrentData is the response data from createtorrent endpoint.
type torboxCreateTorrentData struct {
	TorrentID int    `json:"torrent_id"`
	Name      string `json:"name"`
	Hash      string `json:"hash"`
	AuthID    string `json:"auth_id"`
}

// torboxTorrent represents a torrent in Torbox.
type torboxTorrent struct {
	ID               int          `json:"id"`
	Hash             string       `json:"hash"`
	CreatedAt        string       `json:"created_at"`
	UpdatedAt        string       `json:"updated_at"`
	Magnet           string       `json:"magnet"`
	Size             int64        `json:"size"`
	Active           bool         `json:"active"`
	AuthID           string       `json:"auth_id"`
	DownloadState    string       `json:"download_state"` // cached, completed, downloading, etc.
	Seeds            int          `json:"seeds"`
	Peers            int          `json:"peers"`
	Ratio            float32      `json:"ratio"`
	Progress         float32      `json:"progress"`
	DownloadSpeed    int          `json:"download_speed"`
	UploadSpeed      int          `json:"upload_speed"`
	Name             string       `json:"name"`
	ETA              int          `json:"eta"`
	Server           int          `json:"server"`
	TorrentFile      bool         `json:"torrent_file"`
	ExpiresAt        string       `json:"expires_at"`
	DownloadPresent  bool         `json:"download_present"`
	DownloadFinished bool         `json:"download_finished"`
	Files            []torboxFile `json:"files"`
	InactiveCheck    int          `json:"inactive_check"`
	Availability     int          `json:"availability"`
}

// torboxFile represents a file within a torrent.
type torboxFile struct {
	ID        int    `json:"id"`
	MD5       string `json:"md5"`
	S3Path    string `json:"s3_path"`
	Name      string `json:"name"`
	Size      int64  `json:"size"`
	MimeType  string `json:"mimetype"`
	ShortName string `json:"short_name"`
}

// torboxTorrentInfo contains only the stable fields needed for playback. TorBox
// has changed types on unrelated mylist fields over time, so decoding the full
// torrent record makes playback unnecessarily sensitive to API drift.
type torboxTorrentInfo struct {
	ID            int          `json:"id"`
	Hash          string       `json:"hash"`
	Size          int64        `json:"size"`
	DownloadState string       `json:"download_state"`
	Name          string       `json:"name"`
	Files         []torboxFile `json:"files"`
}

// torboxCachedItem represents a cached torrent check result.
type torboxCachedItem struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Hash  string `json:"hash"`
	Files []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"files"`
}

// doRequest performs an HTTP request with authorization.
func (c *TorboxClient) doRequest(req *http.Request) (*http.Response, error) {
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.apiKey))
	req.Header.Set("User-Agent", "mediastorm/1.0")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	return resp, urlredact.Error(err)
}

func torboxAuthError(statusCode int, body []byte) error {
	if statusCode != http.StatusUnauthorized && statusCode != http.StatusForbidden {
		return nil
	}

	bodyText := strings.TrimSpace(string(body))
	if strings.Contains(strings.ToLower(bodyText), "error code: 1010") {
		return fmt.Errorf("torbox request blocked by Cloudflare (error code 1010)")
	}

	return fmt.Errorf("torbox authentication failed: invalid API key")
}

// AddMagnet adds a magnet link to Torbox and returns the torrent ID.
func (c *TorboxClient) AddMagnet(ctx context.Context, magnetURL string) (*AddMagnetResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("torbox API key not configured")
	}

	trimmedMagnet := strings.TrimSpace(magnetURL)
	if trimmedMagnet == "" {
		return nil, fmt.Errorf("magnet URL is required")
	}

	endpoint := fmt.Sprintf("%s/torrents/createtorrent", c.baseURL)

	formData := url.Values{}
	formData.Set("magnet", trimmedMagnet)
	formData.Set("seed", "1") // Auto seed
	formData.Set("allow_zip", "false")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formData.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build add magnet request: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, fmt.Errorf("add magnet request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("torbox authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	var result torboxResponse[torboxCreateTorrentData]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode add magnet response: %w", err)
	}

	if !result.Success {
		// Check for active download limit error - try auto-clearing if enabled
		if strings.Contains(result.Error, "ACTIVE_LIMIT") && c.autoClearQueue {
			log.Printf("[torbox] hit active download limit, auto-clearing downloading torrents...")
			cleared, clearErr := c.clearDownloadingTorrents(ctx)
			if clearErr != nil {
				log.Printf("[torbox] failed to clear queue: %v", clearErr)
				return nil, fmt.Errorf("add magnet failed: %s (error: %s) - auto-clear also failed: %v", result.Detail, result.Error, clearErr)
			}

			if cleared > 0 {
				// Retry the request
				log.Printf("[torbox] cleared %d torrents, retrying add magnet...", cleared)
				return c.AddMagnet(ctx, magnetURL) // Recursive retry
			}

			// Nothing was cleared (all were cached), still at limit
			return nil, fmt.Errorf("add magnet failed: %s (error: %s) - no downloading torrents to clear", result.Detail, result.Error)
		}

		return nil, fmt.Errorf("add magnet failed: %s (error: %s)", result.Detail, result.Error)
	}

	// Check for valid torrent ID - if 0, the torrent may already exist or response format is different
	if result.Data.TorrentID == 0 {
		log.Printf("[torbox] WARNING: add magnet returned torrent_id=0")

		// Try to find existing torrent by hash if we can extract it from the magnet
		// For now, return an error as ID 0 is not usable
		return nil, fmt.Errorf("add magnet returned invalid torrent_id=0 (torrent may already exist or API error)")
	}

	log.Printf("[torbox] magnet added: torrent_id=%d hash=%s name=%s", result.Data.TorrentID, result.Data.Hash, result.Data.Name)

	return &AddMagnetResult{
		ID:  strconv.Itoa(result.Data.TorrentID),
		URI: trimmedMagnet,
	}, nil
}

// AddTorrentFile uploads a .torrent file to Torbox and returns the torrent ID.
func (c *TorboxClient) AddTorrentFile(ctx context.Context, torrentData []byte, filename string) (*AddMagnetResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("torbox API key not configured")
	}

	if len(torrentData) == 0 {
		return nil, fmt.Errorf("torrent data is empty")
	}

	if filename == "" {
		filename = "upload.torrent"
	}

	endpoint := fmt.Sprintf("%s/torrents/createtorrent", c.baseURL)

	// Create multipart form
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	// Add the torrent file
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return nil, fmt.Errorf("create form file: %w", err)
	}

	if _, err := part.Write(torrentData); err != nil {
		return nil, fmt.Errorf("write torrent data: %w", err)
	}

	// Add additional form fields
	if err := writer.WriteField("seed", "1"); err != nil {
		return nil, fmt.Errorf("write seed field: %w", err)
	}
	if err := writer.WriteField("allow_zip", "false"); err != nil {
		return nil, fmt.Errorf("write allow_zip field: %w", err)
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return nil, fmt.Errorf("build add torrent request: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, fmt.Errorf("add torrent request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("torbox authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	var result torboxResponse[torboxCreateTorrentData]
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode add torrent response: %w", err)
	}

	if !result.Success {
		return nil, fmt.Errorf("add torrent failed: %s (error: %s)", result.Detail, result.Error)
	}

	log.Printf("[torbox] torrent file uploaded: torrent_id=%d hash=%s name=%s", result.Data.TorrentID, result.Data.Hash, result.Data.Name)

	return &AddMagnetResult{
		ID:  strconv.Itoa(result.Data.TorrentID),
		URI: filename,
	}, nil
}

// GetTorrentInfo retrieves information about a torrent by ID.
func (c *TorboxClient) GetTorrentInfo(ctx context.Context, torrentID string) (*TorrentInfo, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("torbox API key not configured")
	}

	trimmedID := strings.TrimSpace(torrentID)
	if trimmedID == "" {
		return nil, fmt.Errorf("torrent ID is required")
	}

	// ID 0 is invalid - Torbox uses positive integers for torrent IDs
	if trimmedID == "0" {
		return nil, fmt.Errorf("invalid torrent ID: 0 (torrent may not have been added)")
	}

	endpoint := fmt.Sprintf("%s/torrents/mylist?id=%s", c.baseURL, trimmedID)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build torrent info request: %w", err)
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, fmt.Errorf("torrent info request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("torbox authentication failed: invalid API key")
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	torrent, err := parseTorboxTorrentInfoResponse(body, trimmedID)
	if err != nil {
		return nil, err
	}

	// Convert to provider-agnostic TorrentInfo
	info := &TorrentInfo{
		ID:       strconv.Itoa(torrent.ID),
		Filename: torrent.Name,
		Hash:     torrent.Hash,
		Bytes:    torrent.Size,
		Status:   c.mapDownloadState(torrent.DownloadState),
		Files:    make([]File, 0, len(torrent.Files)),
		Links:    make([]string, 0, len(torrent.Files)),
	}

	// Convert files
	for _, f := range torrent.Files {
		info.Files = append(info.Files, File{
			ID:       f.ID,
			Path:     f.Name,
			Bytes:    f.Size,
			Selected: 1, // Torbox auto-selects all files
		})
		// Generate download link for each file
		// Format: torrent_id:file_id (we'll resolve actual URL in UnrestrictLink)
		info.Links = append(info.Links, fmt.Sprintf("%d:%d", torrent.ID, f.ID))
	}

	return info, nil
}

func parseTorboxTorrentInfoResponse(body []byte, torrentID string) (torboxTorrentInfo, error) {
	var envelope torboxResponse[json.RawMessage]
	if err := json.Unmarshal(body, &envelope); err != nil {
		return torboxTorrentInfo{}, fmt.Errorf("decode torrent info response: %w", err)
	}
	if !envelope.Success {
		return torboxTorrentInfo{}, fmt.Errorf("get torrent info failed: %s (error: %s)", envelope.Detail, envelope.Error)
	}

	targetID, err := strconv.Atoi(strings.TrimSpace(torrentID))
	if err != nil || targetID <= 0 {
		return torboxTorrentInfo{}, fmt.Errorf("invalid torrent ID: %s", torrentID)
	}

	data := bytes.TrimSpace(envelope.Data)
	if len(data) == 0 {
		return torboxTorrentInfo{}, fmt.Errorf("decode torrent info response: missing data")
	}

	switch data[0] {
	case '{':
		var torrent torboxTorrentInfo
		if err := json.Unmarshal(data, &torrent); err != nil {
			return torboxTorrentInfo{}, fmt.Errorf("decode torrent info object: %w", err)
		}
		if torrent.ID != targetID {
			return torboxTorrentInfo{}, fmt.Errorf("torrent ID %s not found in Torbox response", torrentID)
		}
		return torrent, nil
	case '[':
		var torrents []torboxTorrentInfo
		if err := json.Unmarshal(data, &torrents); err != nil {
			return torboxTorrentInfo{}, fmt.Errorf("decode torrent info array: %w", err)
		}
		for _, torrent := range torrents {
			if torrent.ID == targetID {
				return torrent, nil
			}
		}
		return torboxTorrentInfo{}, fmt.Errorf("torrent ID %s not found in Torbox response", torrentID)
	default:
		return torboxTorrentInfo{}, fmt.Errorf("decode torrent info response: unsupported data shape")
	}
}

// mapDownloadState converts Torbox download states to provider-agnostic status.
func (c *TorboxClient) mapDownloadState(state string) string {
	switch strings.ToLower(state) {
	case "cached", "completed":
		return "downloaded"
	case "downloading", "metadl", "checkingresumedata":
		return "downloading"
	case "paused":
		return "paused"
	case "uploading":
		return "uploading"
	default:
		return state
	}
}

// SelectFiles is a no-op for Torbox since files are auto-selected.
// Torbox doesn't require explicit file selection like Real-Debrid.
func (c *TorboxClient) SelectFiles(ctx context.Context, torrentID string, fileIDs string) error {
	// Torbox auto-selects all files, so this is a no-op
	log.Printf("[torbox] SelectFiles called for torrent %s (no-op, Torbox auto-selects)", torrentID)
	return nil
}
