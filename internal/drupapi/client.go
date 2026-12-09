// Package drupapi implements the HTTP client for the Drupal Modules API
// (https://drup-api.nireneko.com).
//
// Auth & fallback behavior:
//  1. Public tier: always tries the public drup-api endpoint first without X-Drup-Key.
//  2. Authenticated tier: if the public tier fails and an API key is configured
//     for drup_api in ~/.config/drup/credentials.json, retries against the
//     configured base_url with X-Drup-Key.
//  3. If no API key is configured when the public tier fails, returns ErrNoAPIKey
//     immediately without making a second request so callers fall back to updates.drupal.org.
package drupapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nireneko/drup/internal/credentials"
)

const (
	// HeaderAPIKey is the custom authentication header sent when required.
	HeaderAPIKey = "X-Drup-Key"
	// MaxModulesPerVersionsRequest is the API batch limit per GET /versions call.
	MaxModulesPerVersionsRequest = 20

	maxResponseBytes = 4 << 20 // 4 MiB
)

// ErrNoAPIKey is returned when the public tier fails and no drup_api key is configured.
var ErrNoAPIKey = errors.New("drup_api: public tier failed and no API key configured")

// Release describes a compatible published release returned by GET /versions.
type Release struct {
	Version           string   `json:"version"`
	Tag               *string  `json:"tag"`
	CoreCompatibility *string  `json:"core_compatibility"`
	ReleaseDate       *string  `json:"release_date"`
	SecurityCovered   bool     `json:"security_covered"`
	Insecure          bool     `json:"insecure"`
	ReleaseTypes      []string `json:"release_types"`
}

// ModuleVersionResult is the compatibility entry for one module.
type ModuleVersionResult struct {
	MachineName       string    `json:"machine_name"`
	Status            string    `json:"status"`
	Found             bool      `json:"found"`
	Title             *string   `json:"title"`
	MaintenanceStatus string    `json:"maintenance_status"`
	SyncedAt          string    `json:"synced_at"`
	Stale             bool      `json:"stale"`
	Releases          []Release `json:"releases"`
}

// VersionsResponse is the payload for GET /api/v1/drupal-modules/versions.
type VersionsResponse struct {
	Core    string                `json:"core"`
	Modules []ModuleVersionResult `json:"modules"`
}

// UpgradeRecord represents one community-reported module upgrade attempt.
type UpgradeRecord struct {
	ID               int64   `json:"id"`
	MachineName      string  `json:"machine_name"`
	FromVersionMinor string  `json:"from_version_minor"`
	FromVersionExact string  `json:"from_version_exact"`
	ToVersion        string  `json:"to_version"`
	FromCore         int     `json:"from_core"`
	ToCore           int     `json:"to_core"`
	Status           string  `json:"status"`
	Notes            *string `json:"notes"`
	ReportedAt       string  `json:"reported_at"`
}

// UpgradesQuery filters GET /api/v1/drupal-modules/upgrades.
type UpgradesQuery struct {
	Module      string
	FromVersion string
	FromCore    string
	ToCore      string
	Limit       int
}

// UpgradesResponse is the payload for GET /api/v1/drupal-modules/upgrades.
type UpgradesResponse struct {
	MachineName      string          `json:"machine_name"`
	QueriedVersion   string          `json:"queried_version"`
	FromVersionMinor string          `json:"from_version_minor"`
	FromCore         *int            `json:"from_core"`
	ToCore           *int            `json:"to_core"`
	Total            int             `json:"total"`
	Upgrades         []UpgradeRecord `json:"upgrades"`
}

// CreateUpgradeRequest is the payload for POST /api/v1/drupal-modules/upgrades.
type CreateUpgradeRequest struct {
	MachineName string  `json:"machine_name"`
	FromVersion string  `json:"from_version"`
	ToVersion   string  `json:"to_version"`
	FromCore    string  `json:"from_core"`
	ToCore      string  `json:"to_core"`
	Status      string  `json:"status"`
	Notes       *string `json:"notes,omitempty"`
}

type cachedVersions struct {
	etag string
	resp VersionsResponse
}

// Client communicates with drup-api.nireneko.com.
type Client struct {
	publicBaseURL string
	authBaseURL   string
	apiKey        string
	httpClient    *http.Client

	cacheMu sync.RWMutex
	cache   map[string]cachedVersions
}

// NewClient constructs a Client with explicit baseURL (used for both public and
// authenticated tiers), apiKey, and http.Client.
func NewClient(baseURL, apiKey string, httpClient *http.Client) *Client {
	if baseURL == "" {
		baseURL = credentials.DefaultDrupAPIBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{
		publicBaseURL: baseURL,
		authBaseURL:   baseURL,
		apiKey:        strings.TrimSpace(apiKey),
		httpClient:    httpClient,
		cache:         map[string]cachedVersions{},
	}
}

// NewClientFromCredentials constructs a Client that always tries the hardcoded
// public drup-api endpoint first and falls back to the configured drup_api
// credentials (base_url + X-Drup-Key) if the public endpoint fails.
func NewClientFromCredentials(httpClient *http.Client) (*Client, error) {
	cfg, ok, err := credentials.Get(credentials.ProviderDrupAPI)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	authURL := credentials.DefaultDrupAPIBaseURL
	apiKey := ""
	if ok {
		if cfg.BaseURL != "" {
			authURL = strings.TrimRight(cfg.BaseURL, "/")
		}
		apiKey = strings.TrimSpace(cfg.APIKey)
	}
	return &Client{
		publicBaseURL: credentials.DefaultDrupAPIBaseURL,
		authBaseURL:   authURL,
		apiKey:        apiKey,
		httpClient:    httpClient,
		cache:         map[string]cachedVersions{},
	}, nil
}

// HasAPIKey reports whether the client is configured with a non-empty API key.
func (c *Client) HasAPIKey() bool {
	return c != nil && c.apiKey != ""
}

// GetVersions queries GET /api/v1/drupal-modules/versions, automatically chunking
// requests into batches of MaxModulesPerVersionsRequest (20) and using ETag caching.
func (c *Client) GetVersions(ctx context.Context, core string, modules []string) (*VersionsResponse, error) {
	core = strings.TrimSpace(core)
	if core == "" {
		return nil, fmt.Errorf("drupapi: core version is required")
	}
	cleanModules := make([]string, 0, len(modules))
	for _, m := range modules {
		m = strings.TrimSpace(strings.ToLower(m))
		if m != "" {
			cleanModules = append(cleanModules, m)
		}
	}
	if len(cleanModules) == 0 {
		return nil, fmt.Errorf("drupapi: at least one module is required")
	}

	combined := &VersionsResponse{
		Core:    core,
		Modules: make([]ModuleVersionResult, 0, len(cleanModules)),
	}
	for start := 0; start < len(cleanModules); start += MaxModulesPerVersionsRequest {
		end := start + MaxModulesPerVersionsRequest
		if end > len(cleanModules) {
			end = len(cleanModules)
		}
		batchResp, err := c.getVersionsBatch(ctx, core, cleanModules[start:end])
		if err != nil {
			return nil, err
		}
		if batchResp.Core != "" {
			combined.Core = batchResp.Core
		}
		combined.Modules = append(combined.Modules, batchResp.Modules...)
	}
	return combined, nil
}

func (c *Client) getVersionsBatch(ctx context.Context, core string, modules []string) (*VersionsResponse, error) {
	q := url.Values{}
	q.Set("core", core)
	q.Set("modules", strings.Join(modules, ","))
	pathAndQuery := "/api/v1/drupal-modules/versions?" + q.Encode()
	cacheKey := core + "|" + strings.Join(modules, ",")

	c.cacheMu.RLock()
	cached, hasCached := c.cache[cacheKey]
	c.cacheMu.RUnlock()

	extraHeaders := map[string]string{}
	if hasCached && cached.etag != "" {
		extraHeaders["If-None-Match"] = cached.etag
	}

	status, etag, body, err := c.doWithAuthFallback(ctx, http.MethodGet, pathAndQuery, nil, extraHeaders)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotModified && hasCached {
		copyResp := cached.resp
		return &copyResp, nil
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("drupapi GET /versions returned HTTP %d: %s", status, truncateSnippet(body))
	}

	var parsed VersionsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("drupapi decode /versions: %w", err)
	}
	if etag != "" {
		c.cacheMu.Lock()
		c.cache[cacheKey] = cachedVersions{etag: etag, resp: parsed}
		c.cacheMu.Unlock()
	}
	return &parsed, nil
}

// GetUpgrades queries GET /api/v1/drupal-modules/upgrades.
func (c *Client) GetUpgrades(ctx context.Context, query UpgradesQuery) (*UpgradesResponse, error) {
	module := strings.TrimSpace(strings.ToLower(query.Module))
	fromVer := strings.TrimSpace(query.FromVersion)
	if module == "" || fromVer == "" {
		return nil, fmt.Errorf("drupapi: module and from_version are required")
	}

	q := url.Values{}
	q.Set("module", module)
	q.Set("from_version", fromVer)
	if strings.TrimSpace(query.FromCore) != "" {
		q.Set("from_core", strings.TrimSpace(query.FromCore))
	}
	if strings.TrimSpace(query.ToCore) != "" {
		q.Set("to_core", strings.TrimSpace(query.ToCore))
	}
	if query.Limit > 0 {
		q.Set("limit", strconv.Itoa(query.Limit))
	}

	pathAndQuery := "/api/v1/drupal-modules/upgrades?" + q.Encode()
	status, _, body, err := c.doWithAuthFallback(ctx, http.MethodGet, pathAndQuery, nil, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("drupapi GET /upgrades returned HTTP %d: %s", status, truncateSnippet(body))
	}

	var parsed UpgradesResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("drupapi decode /upgrades: %w", err)
	}
	return &parsed, nil
}

// ReportUpgrade submits a module upgrade outcome to POST /api/v1/drupal-modules/upgrades.
func (c *Client) ReportUpgrade(ctx context.Context, req CreateUpgradeRequest) (*UpgradeRecord, error) {
	req.MachineName = strings.TrimSpace(strings.ToLower(req.MachineName))
	if req.MachineName == "" || req.FromVersion == "" || req.ToVersion == "" || req.FromCore == "" || req.ToCore == "" {
		return nil, fmt.Errorf("drupapi: machine_name, from_version, to_version, from_core, and to_core are required")
	}
	if req.Status != "success" && req.Status != "failed" {
		return nil, fmt.Errorf("drupapi: invalid status %q (must be success or failed)", req.Status)
	}
	if req.Notes != nil && len(*req.Notes) > 2000 {
		trimmed := (*req.Notes)[:2000]
		req.Notes = &trimmed
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("drupapi encode /upgrades: %w", err)
	}

	pathAndQuery := "/api/v1/drupal-modules/upgrades"
	status, _, body, err := c.doWithAuthFallback(ctx, http.MethodPost, pathAndQuery, payload, map[string]string{
		"Content-Type": "application/json",
	})
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return nil, fmt.Errorf("drupapi POST /upgrades returned HTTP %d: %s", status, truncateSnippet(body))
	}

	var rec UpgradeRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return nil, fmt.Errorf("drupapi decode POST /upgrades: %w", err)
	}
	return &rec, nil
}

// doWithAuthFallback tries the public endpoint without X-Drup-Key first; if it
// fails (transport error or non-2xx/304 status) and an API key is configured,
// retries against authBaseURL with X-Drup-Key. Without an API key, returns
// ErrNoAPIKey immediately so callers fall back to updates.drupal.org.
func (c *Client) doWithAuthFallback(ctx context.Context, method, pathAndQuery string, body []byte, extraHeaders map[string]string) (int, string, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	var pubErr error
	var pubStatus int
	if c.publicBaseURL != "" {
		status, etag, respBody, err := c.doOnce(ctx, method, c.publicBaseURL+pathAndQuery, body, extraHeaders, false)
		if err == nil && isSuccessOrNotModified(status) {
			return status, etag, respBody, nil
		}
		pubErr = err
		pubStatus = status
	}

	if !c.HasAPIKey() {
		if pubErr != nil {
			return pubStatus, "", nil, fmt.Errorf("%w: %v", ErrNoAPIKey, pubErr)
		}
		return pubStatus, "", nil, fmt.Errorf("%w (HTTP %d)", ErrNoAPIKey, pubStatus)
	}

	return c.doOnce(ctx, method, c.authBaseURL+pathAndQuery, body, extraHeaders, true)
}

func isSuccessOrNotModified(status int) bool {
	return (status >= 200 && status < 300) || status == http.StatusNotModified
}

func (c *Client) doOnce(ctx context.Context, method, endpoint string, body []byte, extraHeaders map[string]string, withKey bool) (int, string, []byte, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return 0, "", nil, fmt.Errorf("drupapi build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "drup-cli")
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	if withKey && c.apiKey != "" {
		req.Header.Set(HeaderAPIKey, c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, "", nil, fmt.Errorf("drupapi request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, resp.Header.Get("ETag"), nil, fmt.Errorf("drupapi read response: %w", err)
	}
	return resp.StatusCode, resp.Header.Get("ETag"), respBody, nil
}

func truncateSnippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}
