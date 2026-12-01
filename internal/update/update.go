package update

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// httpClient is the HTTP client for GitHub API and downloads.
// Package-level var for testability.
var httpClient = &http.Client{Timeout: 5 * time.Minute}

// releasesURL is the template for GitHub Releases API.
// Package-level var for testability.
var releasesURL = "https://api.github.com/repos/%s/%s/releases/latest"

// githubRelease is the JSON response from GitHub Releases API.
type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

const maxMetadataResponseBytes = 10 << 20 // 10 MiB cap for release JSON / checksums.txt

// retryBaseDelay controls backoff between transient HTTP retries.
// Package-level var for testability.
var retryBaseDelay = 250 * time.Millisecond

func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// httpGetWithRetry performs a GET with bounded exponential backoff on
// transient transport errors and 429/5xx responses.
func httpGetWithRetry(url string) (*http.Response, error) {
	const maxAttempts = 3
	var lastErr error
	var lastStatus int

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := httpClient.Get(url)
		if err != nil {
			lastErr = err
			if attempt < maxAttempts {
				time.Sleep(retryBaseDelay * time.Duration(1<<(attempt-1)))
				continue
			}
			return nil, lastErr
		}
		if !isRetryableStatus(resp.StatusCode) {
			return resp, nil
		}
		lastStatus = resp.StatusCode
		_ = resp.Body.Close()
		if attempt < maxAttempts {
			time.Sleep(retryBaseDelay * time.Duration(1<<(attempt-1)))
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return &http.Response{StatusCode: lastStatus, Body: http.NoBody}, nil
}

// CheckLatest checks GitHub Releases for the latest version.
// goos/goarch determine which asset to select (e.g. "linux", "amd64").
// Returns version (without "v" prefix), asset download URL, and error.
func CheckLatest(owner, repo, goos, goarch string) (version, assetURL string, err error) {
	url := fmt.Sprintf(releasesURL, owner, repo)
	resp, err := httpGetWithRetry(url)
	if err != nil {
		return "", "", fmt.Errorf("fetch releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("GitHub API: HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataResponseBytes))
	if err != nil {
		return "", "", fmt.Errorf("read response: %w", err)
	}

	var release githubRelease
	if err := json.Unmarshal(data, &release); err != nil {
		return "", "", fmt.Errorf("parse release: %w", err)
	}

	version = strings.TrimPrefix(release.TagName, "v")

	// Filter assets by OS/arch pattern (infix: _{goos}_{goarch}.)
	pattern := fmt.Sprintf("_%s_%s.", goos, goarch)
	for _, asset := range release.Assets {
		if strings.Contains(asset.Name, pattern) {
			return version, asset.BrowserDownloadURL, nil
		}
	}

	return "", "", fmt.Errorf("no release asset found for %s/%s", goos, goarch)
}
