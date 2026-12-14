package handlers

import (
	"context"
	"encoding/json"
	"encoding/xml"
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
)

func decypharrAuthHint(engine config.UsenetEngineSettings, err error) string {
	if !strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") || err == nil {
		return ""
	}
	if !strings.Contains(err.Error(), "Host and token are required for authentication") {
		return ""
	}
	return "Decypharr rejected the SAB-compatible API because Decypharr login/auth is enabled. Enter Decypharr's login username and password in API Username and API Password, or use the Arr host/token pair Decypharr expects for SAB clients."
}

func usenetEngineStatusProbeJobID(engine config.UsenetEngineSettings) string {
	engineType := strings.ToLower(strings.TrimSpace(engine.Type))
	if engineType == "nzbdav" || engineType == "nzbdavex" {
		return "00000000-0000-4000-8000-000000000000"
	}
	return "strmr-connection-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

func testUsenetEngineWebDAV(ctx context.Context, engine config.UsenetEngineSettings) error {
	base := strings.TrimSpace(engine.WebDAVBaseURL)
	if base == "" {
		return fmt.Errorf("webdavBaseUrl is required")
	}
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", base, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Depth", "0")
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "PROPFIND", req)
	if err != nil {
		return fmt.Errorf("send PROPFIND request: %w", err)
	}
	defer resp.Body.Close()
	// Prefix-routed servers (e.g. the built-in engine's /webdav/) 404 the
	// slash-less collection URL; retry once with a trailing slash.
	if resp.StatusCode == http.StatusNotFound && !strings.HasSuffix(base, "/") {
		slashReq, slashErr := http.NewRequestWithContext(ctx, "PROPFIND", base+"/", nil)
		if slashErr != nil {
			return fmt.Errorf("build request: %w", slashErr)
		}
		slashReq.Header.Set("Depth", "0")
		if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
			slashReq.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
		}
		slashResp, slashErr := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "PROPFIND", slashReq)
		if slashErr == nil {
			defer slashResp.Body.Close()
			if slashResp.StatusCode != http.StatusNotFound {
				base += "/"
				resp = slashResp
			}
		}
	}
	if resp.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	if resp.StatusCode == http.StatusNotImplemented {
		fallbackReq, fallbackErr := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
		if fallbackErr != nil {
			return fmt.Errorf("build GET fallback: %w", fallbackErr)
		}
		if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
			fallbackReq.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
		}
		fallbackResp, fallbackErr := (&http.Client{Timeout: 12 * time.Second}).Do(fallbackReq)
		if fallbackErr != nil {
			return fmt.Errorf("send GET fallback request: %w", fallbackErr)
		}
		defer fallbackResp.Body.Close()
		if fallbackResp.StatusCode >= 200 && fallbackResp.StatusCode < 400 {
			return nil
		}
		return fmt.Errorf("GET returned HTTP %d", fallbackResp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("PROPFIND returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func discoverUsenetEngineWebDAVCategory(ctx context.Context, engine config.UsenetEngineSettings) (string, error) {
	category := usenetEngineCategoryForAdminTest(engine)
	if category == "" {
		return "", nil
	}
	completeDir := usenetEngineCompleteDirForAdminTest(engine)
	rootEntries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil {
		return "", err
	}
	for _, entry := range rootEntries {
		if !entry.IsDir {
			continue
		}
		if strings.EqualFold(entry.Name, category) {
			if completeDir != "" {
				children, childErr := listAdminWebDAVDirectory(ctx, engine, entry.URL)
				if childErr == nil {
					for _, child := range children {
						if child.IsDir && strings.EqualFold(child.Name, completeDir) {
							return fmt.Sprintf("WebDAV category scan found %q", path.Join(category, completeDir)), nil
						}
					}
				}
			}
			return fmt.Sprintf("WebDAV category scan found %q", category), nil
		}
		if completeDir != "" && strings.EqualFold(entry.Name, completeDir) {
			return fmt.Sprintf("WebDAV category scan found %q", completeDir), nil
		}
	}
	return "", nil
}

func sampleAdminWebDAVRootMessage(ctx context.Context, engine config.UsenetEngineSettings) string {
	entries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil || len(entries) == 0 {
		return ""
	}
	limit := len(entries)
	if limit > 6 {
		limit = 6
	}
	names := make([]string, 0, limit)
	for _, entry := range entries[:limit] {
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			continue
		}
		if entry.IsDir {
			name += "/"
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return ""
	}
	suffix := ""
	if len(entries) > limit {
		suffix = fmt.Sprintf(" and %d more", len(entries)-limit)
	}
	return fmt.Sprintf("WebDAV root sample: %s%s", strings.Join(names, ", "), suffix)
}

func listAdminWebDAVDirectory(ctx context.Context, engine config.UsenetEngineSettings, directoryURL string) ([]adminWebDAVEntry, error) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", ensureAdminTrailingSlash(directoryURL), strings.NewReader(`<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:getcontentlength/><D:resourcetype/></D:prop></D:propfind>`))
	if err != nil {
		return nil, fmt.Errorf("build WebDAV listing request: %w", err)
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	if engine.WebDAVUsername != "" || engine.WebDAVPassword != "" {
		req.SetBasicAuth(engine.WebDAVUsername, engine.WebDAVPassword)
	}
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine WebDAV", "Directory listing", req)
	if err != nil {
		return nil, fmt.Errorf("send WebDAV listing request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("WebDAV listing returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var multi adminWebDAVMultiStatus
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&multi); err != nil {
		return nil, fmt.Errorf("parse WebDAV listing: %w", err)
	}
	baseURL, err := url.Parse(ensureAdminTrailingSlash(directoryURL))
	if err != nil {
		return nil, fmt.Errorf("parse WebDAV listing URL: %w", err)
	}
	entries := make([]adminWebDAVEntry, 0, len(multi.Responses))
	for _, response := range multi.Responses {
		entryURL := resolveAdminWebDAVHref(baseURL, response.Href)
		if entryURL == "" || sameAdminURLPath(entryURL, baseURL.String()) {
			continue
		}
		prop := response.firstOKProp()
		name := strings.TrimSpace(prop.DisplayName)
		if name == "" {
			if parsed, parseErr := url.Parse(entryURL); parseErr == nil {
				name = path.Base(strings.TrimRight(parsed.Path, "/"))
			}
		}
		if name == "" || name == "." || name == "/" {
			continue
		}
		entries = append(entries, adminWebDAVEntry{
			Name:  name,
			URL:   entryURL,
			IsDir: prop.ResourceType.Collection != nil || strings.HasSuffix(entryURL, "/"),
		})
	}
	return entries, nil
}

type adminWebDAVEntry struct {
	Name  string
	URL   string
	IsDir bool
}

type adminWebDAVMultiStatus struct {
	Responses []adminWebDAVResponse `xml:"response"`
}

type adminWebDAVResponse struct {
	Href     string                 `xml:"href"`
	PropStat []adminWebDAVPropStats `xml:"propstat"`
}

type adminWebDAVPropStats struct {
	Status string          `xml:"status"`
	Prop   adminWebDAVProp `xml:"prop"`
}

type adminWebDAVProp struct {
	DisplayName  string                  `xml:"displayname"`
	ResourceType adminWebDAVResourceType `xml:"resourcetype"`
}

type adminWebDAVResourceType struct {
	Collection *struct{} `xml:"collection"`
}

func (r adminWebDAVResponse) firstOKProp() adminWebDAVProp {
	for _, propStat := range r.PropStat {
		if strings.Contains(propStat.Status, " 200 ") || strings.HasPrefix(propStat.Status, "HTTP/1.1 200") || strings.TrimSpace(propStat.Status) == "" {
			return propStat.Prop
		}
	}
	if len(r.PropStat) > 0 {
		return r.PropStat[0].Prop
	}
	return adminWebDAVProp{}
}

func usenetEngineCategoryForAdminTest(engine config.UsenetEngineSettings) string {
	category := strings.TrimSpace(engine.Category)
	if category == "" {
		category = strings.TrimSpace(engine.Config["webdavCategory"])
	}
	if category == "" && strings.EqualFold(strings.TrimSpace(engine.Type), "altmount") {
		category = "Default"
	}
	return category
}

func usenetEngineCompleteDirForAdminTest(engine config.UsenetEngineSettings) string {
	completeDir := strings.Trim(strings.TrimSpace(engine.Config["webdavCompleteDir"]), "/")
	if completeDir == "" && strings.EqualFold(strings.TrimSpace(engine.Type), "altmount") {
		completeDir = "complete"
	}
	return completeDir
}

func ensureAdminTrailingSlash(rawURL string) string {
	if strings.HasSuffix(rawURL, "/") {
		return rawURL
	}
	return rawURL + "/"
}

func resolveAdminWebDAVHref(baseURL *url.URL, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	parsed, err := url.Parse(href)
	if err != nil {
		return ""
	}
	return baseURL.ResolveReference(parsed).String()
}

func sameAdminURLPath(a, b string) bool {
	parsedA, errA := url.Parse(a)
	parsedB, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.TrimRight(parsedA.Path, "/") == strings.TrimRight(parsedB.Path, "/")
}

type usenetEngineHistoryResponse struct {
	History struct {
		Slots []usenetEngineHistorySlot `json:"slots"`
	} `json:"history"`
}

type usenetEngineHistorySlot struct {
	Status      string `json:"status"`
	Name        string `json:"name"`
	NZBName     string `json:"nzb_name"`
	StoragePath string `json:"storage_path"`
	Storage     string `json:"storage"`
	Path        string `json:"path"`
	Category    string `json:"category"`
	Cat         string `json:"cat"`
}

type usenetEngineRemoteConfigResponse struct {
	Config struct {
		Misc       map[string]interface{}       `json:"misc"`
		Categories []usenetEngineRemoteCategory `json:"categories"`
	} `json:"config"`
}

type usenetEngineRemoteCategory struct {
	Name string `json:"name"`
	Dir  string `json:"dir"`
}

func getUsenetEngineRemoteConfig(ctx context.Context, engine config.UsenetEngineSettings) (*usenetEngineRemoteConfigResponse, error) {
	apiURL, err := usenetEngineAPIURL(engine, "get_config", nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build get_config request: %w", err)
	}
	applyUsenetEngineAPIAuth(req, engine)
	resp, err := apiusage.Do(&http.Client{Timeout: 12 * time.Second}, "Usenet Engine", "get_config", req)
	if err != nil {
		return nil, fmt.Errorf("send get_config request: %w", err)
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if readErr != nil {
		return nil, fmt.Errorf("read get_config response: %w", readErr)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("get_config returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var parsed usenetEngineRemoteConfigResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parse get_config response: %w", err)
	}
	return &parsed, nil
}

func validateUsenetEngineRemoteConfig(engine config.UsenetEngineSettings, remote *usenetEngineRemoteConfigResponse) error {
	if remote == nil {
		return nil
	}
	category := strings.TrimSpace(engine.Category)
	if category == "" {
		category = strings.TrimSpace(engine.Config["webdavCategory"])
	}
	if category == "" {
		return nil
	}
	for _, candidate := range remote.Config.Categories {
		if strings.EqualFold(strings.TrimSpace(candidate.Name), category) {
			return nil
		}
	}
	available := make([]string, 0, len(remote.Config.Categories))
	for _, candidate := range remote.Config.Categories {
		if strings.TrimSpace(candidate.Name) != "" {
			available = append(available, strings.TrimSpace(candidate.Name))
		}
	}
	if len(available) == 0 {
		return fmt.Errorf("configured category %q was not found in remote config", category)
	}
	return fmt.Errorf("configured category %q was not found in remote config; available categories: %s", category, strings.Join(available, ", "))
}

func explainUsenetEngineRemoteConfigMismatch(ctx context.Context, engine config.UsenetEngineSettings) (string, error) {
	if !strings.EqualFold(strings.TrimSpace(engine.Type), "decypharr") {
		return "", nil
	}
	category := usenetEngineCategoryForAdminTest(engine)
	if category == "" {
		return "", nil
	}
	rootEntries, err := listAdminWebDAVDirectory(ctx, engine, strings.TrimSpace(engine.WebDAVBaseURL))
	if err != nil {
		return "", err
	}
	for _, entry := range rootEntries {
		if entry.IsDir && strings.EqualFold(entry.Name, category) {
			return fmt.Sprintf("%q is exposed as a Decypharr WebDAV custom folder, but Decypharr does not advertise custom folders as SAB-compatible categories. Category will still be sent when submitting NZBs; completed files are discovered under the WebDAV nzbs folder.", category), nil
		}
	}
	return "", nil
}
