package drupalorg

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// HTTPClient is the HTTP client for Drupal.org requests.
// Exported package-level var so other internal packages (e.g. patchreconcile)
// can drive real httptest-backed integration tests through this package's
// existing HTTP + parsing logic instead of duplicating it.
var HTTPClient = &http.Client{Timeout: 30 * time.Second}

// SetHTTPClientForTest overrides the package-level HTTP client for testing.
// Returns a cleanup function that restores the original client.
func SetHTTPClientForTest(c *http.Client) func() {
	orig := HTTPClient
	HTTPClient = c
	return func() { HTTPClient = orig }
}

// doWithRetry wraps an HTTP request function with retry logic.
// 3 attempts max, 500ms base exponential backoff.
// Retryable: 412, 429, 500, 502, 503, 504, and transport errors.
func doWithRetry(fn func() (*http.Response, error)) (*http.Response, error) {
	return doWithRetryCtx(context.Background(), fn)
}

func doWithRetryCtx(ctx context.Context, fn func() (*http.Response, error)) (*http.Response, error) {
	const maxAttempts = 3
	const baseDelay = 500 * time.Millisecond

	if ctx == nil {
		ctx = context.Background()
	}

	var lastErr error
	lastStatus := 0
	lastBody := ""

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := fn()
		if err != nil {
			lastErr = err
			if attempt < maxAttempts {
				delay := baseDelay * time.Duration(1<<(attempt-1))
				log.Printf("drupalorg: attempt %d failed: %v, retrying in %v", attempt, err, delay)
				if err := sleepCtx(ctx, delay); err != nil {
					return nil, err
				}
				continue
			}
			return nil, lastErr
		}

		if !isRetryableStatus(resp.StatusCode) {
			return resp, nil
		}

		// Retryable status: keep the server's explanation before closing the
		// body, so an exhausted retry loop reports why instead of just "3
		// attempts exhausted".
		lastStatus = resp.StatusCode
		if body, readErr := io.ReadAll(io.LimitReader(resp.Body, 200)); readErr == nil {
			lastBody = strings.TrimSpace(string(body))
		}
		_ = resp.Body.Close()
		if attempt < maxAttempts {
			delay := baseDelay * time.Duration(1<<(attempt-1))
			log.Printf("drupalorg: attempt %d got HTTP %d, retrying in %v", attempt, resp.StatusCode, delay)
			if err := sleepCtx(ctx, delay); err != nil {
				return nil, err
			}
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}
	if lastStatus != 0 {
		return nil, fmt.Errorf("all %d attempts exhausted, last response HTTP %d: %s", maxAttempts, lastStatus, lastBody)
	}
	return nil, fmt.Errorf("all %d attempts exhausted", maxAttempts)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isRetryableStatus returns true for HTTP status codes that should trigger a retry.
func isRetryableStatus(code int) bool {
	switch code {
	case 412, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

// releaseBaseURL is the template for release-history lookups.
// Package-level var for testability.
var releaseBaseURL = "https://updates.drupal.org/release-history/%s/current"

// issueBaseURL is the template for issue queue scraping.
// Package-level var for testability.
var issueBaseURL = "https://www.drupal.org/project/issues/%s"

// APID7BaseURL is the template for api-d7 node queries (JSON API — no HTML
// parsing). Exported for the same cross-package testability reason as
// HTTPClient.
var APID7BaseURL = "https://www.drupal.org/api-d7/node.json?field_project_machine_name=%s"

// ReleaseInfo contains D11 compatibility data for a module.
type ReleaseInfo struct {
	Module string `json:"module"`
	HasD11 bool   `json:"has_d11_release"`
	// Found distinguishes "drupal.org has no D11 release for this project"
	// from "drupal.org has never heard of it". The second usually means local
	// code sitting in modules/contrib, and the remedy is the opposite one.
	Found    bool     `json:"found_on_drupalorg"`
	Latest   string   `json:"latest_version"`
	Branches []string `json:"compatible_branches"`
}

// PatchInfo contains data about a patch/diff/MR from an issue.
type PatchInfo struct {
	URL      string `json:"url"`
	Status   string `json:"status"`
	Date     string `json:"date"`
	IsPatch  bool   `json:"is_patch"`
	IssueNID string `json:"issue_nid"`
}

// PatchSearchResult is the structured response from SearchPatches.
// It always includes status, module, message, and suggestion — never a bare empty array.
type PatchSearchResult struct {
	Status     string      `json:"status"` // "patches_found" | "no_patches_found" | "error"
	Module     string      `json:"module"`
	Searched   string      `json:"searched"`
	Message    string      `json:"message"`
	Suggestion string      `json:"suggestion"`
	Patches    []PatchInfo `json:"patches"`
}

// XML structures for release-history parsing.
type releaseHistory struct {
	XMLName  xml.Name  `xml:"project"`
	Name     string    `xml:"name"`
	Releases []release `xml:"releases>release"`
}

type release struct {
	Name    string `xml:"name"`
	Version string `xml:"version"`
	Tag     string `xml:"tag"`
	// CoreCompat holds the composer constraint drupal.org publishes today,
	// e.g. "^10.3 || ^11". The older "Core compatibility" term is gone from
	// the feed, so relying on terms alone reports every module as
	// incompatible.
	CoreCompat string `xml:"core_compatibility"`
	Terms      []term `xml:"terms>term"`
}

type term struct {
	Name  string `xml:"name"`
	Value string `xml:"value"`
}

// apiD7Response is the JSON response from api-d7 node listing.
type apiD7Response struct {
	Nodes []apiD7Node `json:"list"`
	Next  string      `json:"next"`
}

type apiD7Node struct {
	Node apiD7NodeDetail `json:"node"`
}

type apiD7NodeDetail struct {
	NID    string `json:"nid"`
	Title  string `json:"title"`
	Status string `json:"status"`
}

// CheckRelease fetches the release-history XML for a module and determines
// D11 compatibility.
func CheckRelease(module string) (*ReleaseInfo, error) {
	if info, ok := checkReleaseViaDrupAPI(module); ok {
		return info, nil
	}
	url := fmt.Sprintf(releaseBaseURL, module)
	resp, err := doWithRetry(func() (*http.Response, error) {
		return HTTPClient.Get(url)
	})
	if err != nil {
		return nil, fmt.Errorf("fetch release history for %s: %w", module, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return &ReleaseInfo{Module: module, HasD11: false, Found: false, Branches: []string{}}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release history for %s: HTTP %d", module, resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read release history: %w", err)
	}

	// Unknown projects come back as HTTP 200 with an <error> document.
	if bytes.Contains(data, []byte("<error>")) {
		return &ReleaseInfo{Module: module, HasD11: false, Found: false, Branches: []string{}}, nil
	}

	return parseReleaseXML(module, data)
}

func parseReleaseXML(module string, data []byte) (*ReleaseInfo, error) {
	var rh releaseHistory
	if err := xml.Unmarshal(data, &rh); err != nil {
		return nil, fmt.Errorf("parse release XML: %w", err)
	}

	info := &ReleaseInfo{
		Module:   module,
		Found:    true,
		Branches: []string{},
	}

	branchSet := make(map[string]bool)
	for _, rel := range rh.Releases {
		if info.Latest == "" {
			info.Latest = rel.Version
		}
		if rel.CoreCompat != "" {
			branchSet[rel.CoreCompat] = true
			if constraintMatchesDrupal(rel.CoreCompat, 11) {
				info.HasD11 = true
			}
		}
		for _, t := range rel.Terms {
			if t.Name == "Core compatibility" && strings.Contains(t.Value, "Drupal 11") {
				info.HasD11 = true
			}
			if t.Name == "Core compatibility" {
				branchSet[t.Value] = true
			}
		}
	}

	for b := range branchSet {
		info.Branches = append(info.Branches, b)
	}

	// If HasD11 not set from terms, try to check core_version_requirement from info.yml
	if !info.HasD11 && info.Latest != "" {
		// Derive branch name from latest version (e.g., "6.3.0" -> "6.x", "1.13.0" -> "1.x")
		branch := deriveBranch(info.Latest)
		if branch != "" {
			infoYML, err := fetchInfoYML(module, branch)
			if err == nil {
				constraint := parseCoreVersionRequirement(infoYML)
				if constraint != "" {
					info.HasD11 = constraintMatchesDrupal(constraint, 11)
				}
			}
		}
	}

	return info, nil
}

// deriveBranch extracts the branch name from a version string.
// e.g., "6.3.0" -> "6.x", "1.13.0" -> "1.x"
func deriveBranch(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) == 0 {
		return ""
	}
	return parts[0] + ".x"
}

// SearchIssuesAPI queries the Drupal api-d7 endpoint for issue nodes.
// Returns patch info entries extracted from the API response.
func SearchIssuesAPI(module string) ([]PatchInfo, error) {
	url := fmt.Sprintf(APID7BaseURL, module)
	resp, err := doWithRetry(func() (*http.Response, error) {
		return HTTPClient.Get(url)
	})
	if err != nil {
		return nil, fmt.Errorf("fetch api-d7 issues for %s: %w", module, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("api-d7 for %s: HTTP %d", module, resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read api-d7 response: %w", err)
	}

	return parseAPI_D7(data)
}

func parseAPI_D7(data []byte) ([]PatchInfo, error) {
	var resp apiD7Response
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parse api-d7 JSON: %w", err)
	}

	var patches []PatchInfo
	for _, item := range resp.Nodes {
		nid := item.Node.NID
		if nid == "" {
			continue
		}
		patches = append(patches, PatchInfo{
			URL:      fmt.Sprintf("https://www.drupal.org/node/%s", nid),
			Status:   item.Node.Status,
			IssueNID: nid,
		})
	}
	return patches, nil
}

// SearchPatches searches Drupal.org for patches related to a module.
// It tries api-d7 as primary source, then falls back to HTML scraping.
// Results are returned as a structured PatchSearchResult with status, message, and suggestion.
func SearchPatches(query string) (*PatchSearchResult, error) {
	searchURL := fmt.Sprintf(issueBaseURL, query)

	// Try api-d7 first.
	patches, err := SearchIssuesAPI(query)
	if err == nil && len(patches) > 0 {
		sort.Slice(patches, func(i, j int) bool {
			return priority(patches[i].Status) < priority(patches[j].Status)
		})
		return &PatchSearchResult{
			Status:     "patches_found",
			Module:     query,
			Searched:   searchURL,
			Message:    fmt.Sprintf("%d patches found", len(patches)),
			Suggestion: "Apply highest-date RTBC patch first",
			Patches:    patches,
		}, nil
	}

	// Fall back to HTML scraping.
	resp, err := doWithRetry(func() (*http.Response, error) {
		return HTTPClient.Get(searchURL)
	})
	if err != nil {
		return &PatchSearchResult{
			Status:     "error",
			Module:     query,
			Searched:   searchURL,
			Message:    fmt.Sprintf("fetch issues: %v", err),
			Suggestion: "Retry later or check manually",
			Patches:    []PatchInfo{},
		}, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return &PatchSearchResult{
			Status:     "error",
			Module:     query,
			Searched:   searchURL,
			Message:    fmt.Sprintf("issues for %s: HTTP %d", query, resp.StatusCode),
			Suggestion: "Retry later or check manually",
			Patches:    []PatchInfo{},
		}, nil
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return &PatchSearchResult{
			Status:     "error",
			Module:     query,
			Searched:   searchURL,
			Message:    fmt.Sprintf("read issues: %v", err),
			Suggestion: "Retry later or check manually",
			Patches:    []PatchInfo{},
		}, nil
	}

	htmlPatches, err := parseIssueHTML(string(data))
	if err != nil {
		return &PatchSearchResult{
			Status:     "error",
			Module:     query,
			Searched:   searchURL,
			Message:    fmt.Sprintf("parse issues: %v", err),
			Suggestion: "Retry later or check manually",
			Patches:    []PatchInfo{},
		}, nil
	}

	if len(htmlPatches) > 0 {
		return &PatchSearchResult{
			Status:     "patches_found",
			Module:     query,
			Searched:   searchURL,
			Message:    fmt.Sprintf("%d patches found", len(htmlPatches)),
			Suggestion: "Apply highest-date RTBC patch first",
			Patches:    htmlPatches,
		}, nil
	}

	return &PatchSearchResult{
		Status:     "no_patches_found",
		Module:     query,
		Searched:   searchURL,
		Message:    "No patches found on Drupal.org",
		Suggestion: fmt.Sprintf("Create a custom patch or check issue queue manually at %s", searchURL),
		Patches:    []PatchInfo{},
	}, nil
}

func parseIssueHTML(html string) ([]PatchInfo, error) {
	var patches []PatchInfo

	// Simple HTML parsing — look for file links with .patch/.diff extensions.
	// This is a basic parser; a production version would use html.Parse.
	lines := strings.Split(html, "\n")
	for i, line := range lines {
		// Look for file links.
		if !strings.Contains(line, "href=\"/files/issue/") {
			continue
		}

		// Extract URL.
		urlStart := strings.Index(line, "href=\"")
		if urlStart == -1 {
			continue
		}
		urlStart += 6
		urlEnd := strings.Index(line[urlStart:], "\"")
		if urlEnd == -1 {
			continue
		}
		fileURL := "https://www.drupal.org" + line[urlStart:urlStart+urlEnd]

		// Check if it's a patch/diff file.
		isPatch := strings.HasSuffix(fileURL, ".patch") || strings.HasSuffix(fileURL, ".diff")
		isMR := strings.Contains(fileURL, "git.drupal.org")
		if !isPatch && !isMR {
			continue
		}

		// Try to find status in nearby lines.
		status := "Unknown"
		for j := max(0, i-5); j < min(len(lines), i+10); j++ {
			if strings.Contains(lines[j], "class=\"status\"") {
				statusStart := strings.Index(lines[j], "\">")
				if statusStart != -1 {
					statusEnd := strings.Index(lines[j][statusStart+2:], "</")
					if statusEnd != -1 {
						status = lines[j][statusStart+2 : statusStart+2+statusEnd]
					}
				}
				break
			}
		}

		// Try to find date in nearby lines.
		date := ""
		for j := max(0, i-5); j < min(len(lines), i+10); j++ {
			if strings.Contains(lines[j], "<td>") && looksLikeDate(lines[j]) {
				date = extractDate(lines[j])
				break
			}
		}

		patches = append(patches, PatchInfo{
			URL:     fileURL,
			Status:  status,
			Date:    date,
			IsPatch: isPatch,
		})
	}

	// Sort by RTBC priority.
	sort.Slice(patches, func(i, j int) bool {
		return priority(patches[i].Status) < priority(patches[j].Status)
	})

	return patches, nil
}

func priority(status string) int {
	switch status {
	case "RTBC":
		return 0
	case "Fixed":
		return 1
	case "Needs review":
		return 2
	case "Needs work":
		return 3
	default:
		return 4
	}
}

func looksLikeDate(line string) bool {
	// Crude check for date pattern like 2024-01-15.
	return strings.Contains(line, "20") && strings.Count(line, "-") >= 2
}

func extractDate(line string) string {
	// Extract date from <td>2024-01-15</td>.
	start := strings.Index(line, "<td>")
	if start == -1 {
		return ""
	}
	start += 4
	end := strings.Index(line[start:], "</td>")
	if end == -1 {
		return ""
	}
	return strings.TrimSpace(line[start : start+end])
}

// Release represents a single release from Drupal.org release-history XML.
type Release struct {
	Version      string   `json:"version"`
	DrupalCompat []string `json:"drupal_compatibility"`
	ReleaseDate  string   `json:"release_date"`
	IsStable     bool     `json:"is_stable"`
}

// UpgradeRecommendation is the recommended version for a target Drupal major.
type UpgradeRecommendation struct {
	Module       string    `json:"module"`
	Recommended  *Release  `json:"recommended_upgrade"`
	Alternatives []Release `json:"alternative_versions"`
}

// releaseHistoryFull includes status and date for upgrade path parsing.
type releaseHistoryFull struct {
	XMLName xml.Name `xml:"project"`
	Name    string   `xml:"name"`
	// Terms holds the project-level <terms> (e.g. Maintenance status). Go's
	// "terms>term" path binds only to this struct's own direct child node, so
	// this does not interfere with releaseFull.Terms below.
	Terms    []term        `xml:"terms>term"`
	Releases []releaseFull `xml:"releases>release"`
}

type releaseFull struct {
	Name        string          `xml:"name"`
	Version     string          `xml:"version"`
	Tag         string          `xml:"tag"`
	Status      string          `xml:"status"`
	ReleaseDate string          `xml:"date"`
	CoreCompat  string          `xml:"core_compatibility"`
	Terms       []term          `xml:"terms>term"`
	Security    releaseSecurity `xml:"security"`
}

// releaseSecurity captures the feed's per-release <security covered="1">
// element used to derive ReleaseDetail.SecurityCovered.
type releaseSecurity struct {
	Covered string `xml:"covered,attr"`
	Text    string `xml:",chardata"`
}

// releaseHistoryVersionURL is the template for version-specific release-history lookups.
var releaseHistoryVersionURL = "https://updates.drupal.org/release-history/%s/%s"

// releaseHistoryBranch maps a Drupal core version to the branch segment the
// release-history endpoint expects. Contrib for Drupal 8 and later is all
// published under "8.x"; asking for "11" or "11.x" returns an <error>
// document, not a project.
func releaseHistoryBranch(drupalVersion string) string {
	v := strings.TrimSpace(drupalVersion)
	if v == "" || v == "current" {
		return "current"
	}
	major := v
	if idx := strings.IndexAny(major, ".-"); idx > 0 {
		major = major[:idx]
	}
	switch major {
	case "6", "7":
		return major + ".x"
	default:
		// Drupal 8 through 11 and anything newer share the 8.x branch key.
		return "8.x"
	}
}

// FetchReleaseHistory fetches the full release-history XML for a module at a specific Drupal version.
func FetchReleaseHistory(module, drupalVersion string) (*releaseHistoryFull, error) {
	url := fmt.Sprintf(releaseHistoryVersionURL, module, releaseHistoryBranch(drupalVersion))
	resp, err := doWithRetry(func() (*http.Response, error) {
		return HTTPClient.Get(url)
	})
	if err != nil {
		return nil, fmt.Errorf("fetch release history for %s/%s: %w", module, drupalVersion, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release history for %s/%s: HTTP %d", module, drupalVersion, resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read release history: %w", err)
	}

	// Drupal.org answers unknown project/branch combinations with HTTP 200 and
	// an <error> document rather than a 404.
	if bytes.Contains(data, []byte("<error>")) {
		return nil, nil
	}

	var rh releaseHistoryFull
	if err := xml.Unmarshal(data, &rh); err != nil {
		return nil, fmt.Errorf("parse release XML: %w", err)
	}
	return &rh, nil
}

// ReleaseInfoResult is the curated response for ModuleReleaseInfo. It always
// includes status, message, and suggestion — never a bare empty array — so
// an unknown module and a maintained-but-releaseless project are
// distinguishable.
type ReleaseInfoResult struct {
	Status            string          `json:"status"` // releases_found | no_releases_found | not_found
	Module            string          `json:"module"`
	Found             bool            `json:"found"`
	MaintenanceStatus string          `json:"maintenance_status"` // "unknown" when absent
	CoreVersionFilter string          `json:"core_version_filter,omitempty"`
	Message           string          `json:"message"`
	Suggestion        string          `json:"suggestion"`
	Releases          []ReleaseDetail `json:"releases"`
}

// ReleaseDetail is one curated, published release entry.
type ReleaseDetail struct {
	Version           string   `json:"version"`
	Tag               string   `json:"tag"`
	CoreCompatibility string   `json:"core_compatibility"`
	ReleaseType       []string `json:"release_type"` // verbatim feed terms
	Insecure          bool     `json:"insecure"`     // Go-derived
	SecurityCovered   bool     `json:"security_covered"`
	Date              string   `json:"date"` // raw feed value (Unix epoch string), as UpgradePath already exposes it
}

// curateReleases builds a ReleaseInfoResult from a fetched release-history
// document. Every release is gated on status == "published" unconditionally;
// when coreVersion is non-empty, the release's core_compatibility must also
// satisfy it via constraintMatchesDrupal. Never returns nil.
func curateReleases(rh *releaseHistoryFull, coreVersion string) *ReleaseInfoResult {
	result := &ReleaseInfoResult{
		MaintenanceStatus: "unknown",
		CoreVersionFilter: coreVersion,
		Releases:          []ReleaseDetail{},
	}

	for _, t := range rh.Terms {
		if t.Name == "Maintenance status" {
			result.MaintenanceStatus = t.Value
			break
		}
	}

	var filterMajor int
	if coreVersion != "" {
		filterMajor = MajorFromVersion(coreVersion)
	}

	for _, rel := range rh.Releases {
		// Unconditional gate: retracted/unpublished releases never appear,
		// independent of any filter.
		if rel.Status != "published" {
			continue
		}
		if coreVersion != "" {
			// An explicit compatibility assertion is required once a filter is
			// requested; an empty core_compatibility cannot satisfy it.
			if rel.CoreCompat == "" || !constraintMatchesDrupal(rel.CoreCompat, filterMajor) {
				continue
			}
		}

		detail := ReleaseDetail{
			Version:           rel.Version,
			Tag:               rel.Tag,
			CoreCompatibility: rel.CoreCompat,
			ReleaseType:       []string{},
			Date:              rel.ReleaseDate,
			SecurityCovered:   rel.Security.Covered == "1",
		}
		for _, t := range rel.Terms {
			if t.Name != "Release type" {
				continue
			}
			// Fail open: every value is copied verbatim, recognized or not.
			detail.ReleaseType = append(detail.ReleaseType, t.Value)
			if strings.TrimSpace(t.Value) == "Insecure" {
				detail.Insecure = true
			}
		}
		result.Releases = append(result.Releases, detail)
	}

	return result
}

// ModuleReleaseInfo returns curated release info for a module: maintenance
// status plus every published release, optionally filtered to those whose
// core_compatibility satisfies coreVersion (empty string = unfiltered). It
// distinguishes three cases: unknown module (not_found), known module with
// no matching releases (no_releases_found), and matches (releases_found).
// Real transport/parse failures are returned as a Go error rather than
// folded into a status string.
func ModuleReleaseInfo(module, coreVersion string) (*ReleaseInfoResult, error) {
	if res, ok := moduleReleaseInfoViaDrupAPI(module, coreVersion); ok {
		return res, nil
	}
	return moduleReleaseInfoFromDrupalOrg(module, coreVersion)
}

func moduleReleaseInfoFromDrupalOrg(module, coreVersion string) (*ReleaseInfoResult, error) {
	// The versioned endpoint only exposes the historical 8.x/9.x branch for
	// Drupal 10 and 11. Use the current feed, then apply the Composer
	// compatibility constraint locally so ^10.3 || ^11 includes every 11.x.
	rh, err := FetchReleaseHistory(module, "current")
	if err != nil {
		return nil, err
	}
	if rh == nil {
		return &ReleaseInfoResult{
			Status:            "not_found",
			Module:            module,
			Found:             false,
			MaintenanceStatus: "unknown",
			CoreVersionFilter: coreVersion,
			Message:           fmt.Sprintf("no project found on Drupal.org for %q", module),
			Suggestion:        "check the module machine name for typos",
			Releases:          []ReleaseDetail{},
		}, nil
	}

	result := curateReleases(rh, coreVersion)
	result.Module = module
	result.Found = true
	if len(result.Releases) == 0 {
		result.Status = "no_releases_found"
		result.Message = fmt.Sprintf("no published releases found for %q", module)
		result.Suggestion = "check the core_version filter, or the project's maintenance_status"
	} else {
		result.Status = "releases_found"
		result.Message = fmt.Sprintf("%d published release(s) found for %q", len(result.Releases), module)
		result.Suggestion = "pick the release whose core_compatibility matches your target Drupal major"
	}
	return result, nil
}

// MajorFromVersion extracts the leading major number from "11", "11.1" or
// "11.x". Returns 0 when there is none. Exported so MCP handlers in
// internal/app can validate a core_version parameter before calling
// ModuleReleaseInfo, without duplicating this parsing.
func MajorFromVersion(version string) int {
	v := strings.TrimSpace(version)
	if idx := strings.IndexAny(v, ".-"); idx > 0 {
		v = v[:idx]
	}
	major, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return major
}

// UpgradePath finds the recommended version for target Drupal major.
func UpgradePath(module, currentDrupal, targetDrupal string) (*UpgradeRecommendation, error) {
	if rec, ok := upgradePathViaDrupAPI(module, targetDrupal); ok {
		return rec, nil
	}
	rec := &UpgradeRecommendation{
		Module:       module,
		Alternatives: []Release{},
	}

	rh, err := FetchReleaseHistory(module, targetDrupal)
	if err != nil {
		return nil, err
	}

	// Fallback: try current version if target returns nothing.
	if rh == nil || len(rh.Releases) == 0 {
		rh, err = FetchReleaseHistory(module, currentDrupal)
		if err != nil {
			return nil, err
		}
		if rh == nil {
			return rec, nil
		}
	}

	var allReleases []Release
	for _, rel := range rh.Releases {
		r := Release{
			Version:     rel.Version,
			ReleaseDate: rel.ReleaseDate,
			IsStable:    rel.Status == "published",
		}
		if rel.CoreCompat != "" {
			r.DrupalCompat = append(r.DrupalCompat, rel.CoreCompat)
		}
		for _, t := range rel.Terms {
			if t.Name == "Core compatibility" {
				r.DrupalCompat = append(r.DrupalCompat, t.Value)
			}
		}
		// Filter: must be compatible with target Drupal version. The feed
		// publishes composer constraints ("^10.3 || ^11"); the "Drupal 11"
		// literal only appears in the retired terms format.
		compatible := false
		targetKey := "Drupal " + targetDrupal
		targetMajor := MajorFromVersion(targetDrupal)
		for _, c := range r.DrupalCompat {
			if c == targetKey || (targetMajor > 0 && constraintMatchesDrupal(c, targetMajor)) {
				compatible = true
				break
			}
		}
		if !compatible {
			continue
		}
		allReleases = append(allReleases, r)
	}

	if len(allReleases) == 0 {
		return rec, nil
	}

	// Sort by date descending (latest first).
	sort.Slice(allReleases, func(i, j int) bool {
		return allReleases[i].ReleaseDate > allReleases[j].ReleaseDate
	})

	// Prefer latest stable.
	for i, r := range allReleases {
		if r.IsStable {
			rec.Recommended = &allReleases[i]
			break
		}
	}
	// If no stable, use latest.
	if rec.Recommended == nil {
		rec.Recommended = &allReleases[0]
	}

	// Alternatives: up to 5, excluding the recommended.
	for _, r := range allReleases {
		if rec.Recommended != nil && r.Version == rec.Recommended.Version {
			continue
		}
		if len(rec.Alternatives) >= 5 {
			break
		}
		rec.Alternatives = append(rec.Alternatives, r)
	}

	return rec, nil
}

// ModuleMetadata holds module info from Drupal.org.
type ModuleMetadata struct {
	Module      string   `json:"module"`
	Title       string   `json:"title"`
	Maintainers []string `json:"maintainers"`
	Downloads   int      `json:"downloads"`
	LastRelease string   `json:"last_release"`
	OpenIssues  int      `json:"open_issues"`
}

// apiD7NodeFull is the full node detail from api-d7. The endpoint answers with
// a list of matching nodes, never a bare node.
type apiD7NodeFull struct {
	NID            string       `json:"nid"`
	Title          string       `json:"title"`
	FieldDownloads int          `json:"field_download_count"`
	Author         maintainer   `json:"author"`
	ProjectUsage   projectUsage `json:"project_usage"`
	Maintainers    []maintainer `json:"maintainers"`
}

// projectUsage is deliberately tolerant because api-d7 returns some usage
// counts as JSON strings and others as JSON numbers in the same object.
type projectUsage map[string]int

func (p *projectUsage) UnmarshalJSON(data []byte) error {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(data, &values); err != nil {
		return nil
	}

	*p = make(projectUsage, len(values))
	for key, raw := range values {
		var count int
		if json.Unmarshal(raw, &count) == nil {
			(*p)[key] = count
			continue
		}
		var text string
		if json.Unmarshal(raw, &text) == nil {
			if count, err := strconv.Atoi(strings.TrimSpace(text)); err == nil {
				(*p)[key] = count
			}
		}
	}
	return nil
}

type apiD7NodeList struct {
	List []apiD7NodeFull `json:"list"`
}

type maintainer struct {
	Name string `json:"name"`
}

// ModuleInfo fetches module metadata from Drupal.org.
func ModuleInfo(module string) (*ModuleMetadata, error) {
	meta := &ModuleMetadata{
		Module:      module,
		Maintainers: []string{},
	}

	// Fetch node data using the unified api-d7 template.
	url := fmt.Sprintf(APID7BaseURL, module)
	resp, err := doWithRetry(func() (*http.Response, error) {
		return HTTPClient.Get(url)
	})
	if err != nil {
		return nil, fmt.Errorf("fetch module info for %s: %w", module, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("module %q not found", module)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("module info for %s: HTTP %d", module, resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read module info: %w", err)
	}

	var list apiD7NodeList
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("parse module info JSON: %w", err)
	}
	if len(list.List) == 0 {
		return nil, fmt.Errorf("module %q not found on drupal.org", module)
	}
	node := list.List[0]

	meta.Title = node.Title
	meta.Downloads = node.FieldDownloads
	// project_usage counts installs per core branch; the total is a better
	// popularity signal than the absent download counter.
	for _, count := range node.ProjectUsage {
		meta.Downloads += count
	}
	for _, m := range node.Maintainers {
		meta.Maintainers = append(meta.Maintainers, m.Name)
	}
	if len(meta.Maintainers) == 0 && node.Author.Name != "" {
		meta.Maintainers = append(meta.Maintainers, node.Author.Name)
	}

	// Fetch latest release from release-history.
	rh, err := FetchReleaseHistory(module, "current")
	if err == nil && rh != nil && len(rh.Releases) > 0 {
		meta.LastRelease = rh.Releases[0].Version
	}

	return meta, nil
}

// constraintMatchesDrupal checks if a core_version_requirement constraint
// (e.g., "^10.3 || ^11.0") is satisfied by the given Drupal major version.
func constraintMatchesDrupal(constraint string, drupalMajor int) bool {
	// Split on || for OR conditions
	parts := strings.Split(constraint, "||")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if matchesConstraint(part, drupalMajor) {
			return true
		}
	}
	return false
}

// matchesConstraint checks if a single constraint (without ||) matches the Drupal major version.
func matchesConstraint(constraint string, drupalMajor int) bool {
	constraint = strings.TrimSpace(constraint)

	// Handle caret constraints like ^10.3 or ^11.0
	if strings.HasPrefix(constraint, "^") {
		version := strings.TrimPrefix(constraint, "^")
		major, _ := parseMajor(version)
		return major == drupalMajor
	}

	// Handle range constraints like >=10 <12
	if strings.Contains(constraint, ">=") && strings.Contains(constraint, "<") {
		parts := strings.Fields(constraint)
		var minMajor, maxMajor int
		for _, part := range parts {
			if strings.HasPrefix(part, ">=") {
				minMajor, _ = parseMajor(strings.TrimPrefix(part, ">="))
			} else if strings.HasPrefix(part, "<") {
				maxMajor, _ = parseMajor(strings.TrimPrefix(part, "<"))
			}
		}
		return drupalMajor >= minMajor && drupalMajor < maxMajor
	}

	// Open-ended lower bound like ">=9.1", which drupal.org publishes for
	// modules that never capped their compatibility. Reading it as "only 9"
	// reported them as blockers for every later major.
	if strings.HasPrefix(constraint, ">=") {
		minMajor, err := parseMajor(strings.TrimSpace(strings.TrimPrefix(constraint, ">=")))
		if err != nil {
			return false
		}
		return drupalMajor >= minMajor
	}
	if strings.HasPrefix(constraint, ">") {
		minMajor, err := parseMajor(strings.TrimSpace(strings.TrimPrefix(constraint, ">")))
		if err != nil {
			return false
		}
		return drupalMajor > minMajor
	}

	// An upper bound on its own, "<12".
	if strings.HasPrefix(constraint, "<=") {
		maxMajor, err := parseMajor(strings.TrimSpace(strings.TrimPrefix(constraint, "<=")))
		if err != nil {
			return false
		}
		return drupalMajor <= maxMajor
	}
	if strings.HasPrefix(constraint, "<") {
		maxMajor, err := parseMajor(strings.TrimSpace(strings.TrimPrefix(constraint, "<")))
		if err != nil {
			return false
		}
		return drupalMajor < maxMajor
	}

	// Handle simple version like 11.0
	major, _ := parseMajor(constraint)
	return major == drupalMajor
}

// parseMajor extracts the major version from a version string like "10.3.0" or "11.0".
func parseMajor(version string) (int, error) {
	parts := strings.Split(version, ".")
	if len(parts) == 0 {
		return 0, fmt.Errorf("invalid version: %s", version)
	}
	return strconv.Atoi(parts[0])
}

// fetchInfoYML fetches the .info.yml file for a module from git.drupalcode.org.
func fetchInfoYML(module, branch string) (string, error) {
	url := fmt.Sprintf("https://git.drupalcode.org/project/%s/-/raw/%s/%s.info.yml", module, branch, module)
	resp, err := doWithRetry(func() (*http.Response, error) {
		return HTTPClient.Get(url)
	})
	if err != nil {
		return "", fmt.Errorf("fetch info.yml for %s: %w", module, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("info.yml for %s/%s: HTTP %d", module, branch, resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read info.yml: %w", err)
	}

	return string(data), nil
}

// parseCoreVersionRequirement extracts core_version_requirement from info.yml content.
func parseCoreVersionRequirement(infoYML string) string {
	lines := strings.Split(infoYML, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "core_version_requirement:") {
			value := strings.TrimPrefix(line, "core_version_requirement:")
			value = strings.TrimSpace(value)
			// Remove quotes if present
			value = strings.Trim(value, `"'`)
			return value
		}
	}
	return ""
}
