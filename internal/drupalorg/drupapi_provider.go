package drupalorg

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nireneko/drup/internal/drupapi"
)

var getDrupAPIClient = func() (*drupapi.Client, error) {
	// Never hit live drup-api.nireneko.com from unit tests unless explicitly
	// injected via SetDrupAPIClientForTest.
	if testing.Testing() {
		return nil, nil
	}
	return drupapi.NewClientFromCredentials(HTTPClient)
}

// SetDrupAPIClientForTest overrides the drup-api client factory for tests.
// Returns a cleanup function that restores the original factory.
func SetDrupAPIClientForTest(fn func() (*drupapi.Client, error)) func() {
	orig := getDrupAPIClient
	getDrupAPIClient = fn
	return func() { getDrupAPIClient = orig }
}

func tryDrupAPIVersions(core string, modules []string) (*drupapi.VersionsResponse, bool) {
	if strings.TrimSpace(core) == "" || len(modules) == 0 {
		return nil, false
	}
	client, err := getDrupAPIClient()
	if err != nil || client == nil {
		return nil, false
	}
	resp, err := client.GetVersions(context.Background(), core, modules)
	if err != nil {
		return nil, false
	}
	return resp, true
}

func checkReleaseViaDrupAPI(module string) (*ReleaseInfo, bool) {
	resp, ok := tryDrupAPIVersions("11", []string{module})
	if !ok || len(resp.Modules) == 0 {
		return nil, false
	}
	mod := resp.Modules[0]
	info := &ReleaseInfo{
		Module:   module,
		Found:    mod.Found,
		HasD11:   len(mod.Releases) > 0,
		Branches: []string{},
	}
	seenBranch := map[string]bool{}
	for _, rel := range mod.Releases {
		if info.Latest == "" {
			info.Latest = rel.Version
		}
		branch := deriveBranch(rel.Version)
		if branch != "" && !seenBranch[branch] {
			seenBranch[branch] = true
			info.Branches = append(info.Branches, branch)
		}
	}
	return info, true
}

func moduleReleaseInfoViaDrupAPI(module, coreVersion string) (*ReleaseInfoResult, bool) {
	if strings.TrimSpace(coreVersion) == "" {
		return nil, false
	}
	resp, ok := tryDrupAPIVersions(coreVersion, []string{module})
	if !ok || len(resp.Modules) == 0 {
		return nil, false
	}
	return mapModuleVersionResult(modFallbackName(module, resp.Modules[0]), coreVersion), true
}

func upgradePathViaDrupAPI(module, targetDrupal string) (*UpgradeRecommendation, bool) {
	if strings.TrimSpace(targetDrupal) == "" {
		return nil, false
	}
	resp, ok := tryDrupAPIVersions(targetDrupal, []string{module})
	if !ok || len(resp.Modules) == 0 {
		return nil, false
	}
	mod := resp.Modules[0]
	rec := &UpgradeRecommendation{
		Module:       module,
		Alternatives: []Release{},
	}
	if !mod.Found || len(mod.Releases) == 0 {
		return rec, true
	}

	all := make([]Release, 0, len(mod.Releases))
	for _, r := range mod.Releases {
		rel := Release{
			Version:  r.Version,
			IsStable: !r.Insecure && !strings.Contains(r.Version, "-alpha") && !strings.Contains(r.Version, "-beta") && !strings.Contains(r.Version, "-rc") && !strings.Contains(r.Version, "-dev"),
		}
		if r.ReleaseDate != nil {
			rel.ReleaseDate = *r.ReleaseDate
		}
		if r.CoreCompatibility != nil && *r.CoreCompatibility != "" {
			rel.DrupalCompat = []string{*r.CoreCompatibility}
		}
		all = append(all, rel)
	}

	for i, r := range all {
		if r.IsStable {
			rec.Recommended = &all[i]
			break
		}
	}
	if rec.Recommended == nil {
		rec.Recommended = &all[0]
	}
	for _, r := range all {
		if rec.Recommended != nil && r.Version == rec.Recommended.Version {
			continue
		}
		if len(rec.Alternatives) >= 5 {
			break
		}
		rec.Alternatives = append(rec.Alternatives, r)
	}
	return rec, true
}

// BatchModuleReleaseInfo queries drup-api.nireneko.com in batches of 20 and
// falls back per-module to updates.drupal.org if drup-api is unavailable or
// unconfigured.
func BatchModuleReleaseInfo(coreVersion string, modules []string) (map[string]*ReleaseInfoResult, error) {
	out := make(map[string]*ReleaseInfoResult, len(modules))
	if len(modules) == 0 {
		return out, nil
	}
	if resp, ok := tryDrupAPIVersions(coreVersion, modules); ok {
		for _, m := range resp.Modules {
			name := strings.ToLower(strings.TrimSpace(m.MachineName))
			if name != "" {
				out[name] = mapModuleVersionResult(m, coreVersion)
			}
		}
		return out, nil
	}
	for _, raw := range modules {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		res, err := moduleReleaseInfoFromDrupalOrg(name, coreVersion)
		if err != nil {
			return nil, err
		}
		out[name] = res
	}
	return out, nil
}

// GetUpgradeHistory fetches community-reported upgrade outcomes from drup-api.
func GetUpgradeHistory(module, fromVersion, fromCore, toCore string, limit int) (*drupapi.UpgradesResponse, error) {
	client, err := getDrupAPIClient()
	if err != nil {
		return nil, err
	}
	return client.GetUpgrades(context.Background(), drupapi.UpgradesQuery{
		Module:      module,
		FromVersion: fromVersion,
		FromCore:    fromCore,
		ToCore:      toCore,
		Limit:       limit,
	})
}

// ReportModuleUpgrade submits a module upgrade outcome to drup-api.
func ReportModuleUpgrade(req drupapi.CreateUpgradeRequest) (*drupapi.UpgradeRecord, error) {
	client, err := getDrupAPIClient()
	if err != nil {
		return nil, err
	}
	return client.ReportUpgrade(context.Background(), req)
}

func modFallbackName(module string, m drupapi.ModuleVersionResult) drupapi.ModuleVersionResult {
	if m.MachineName == "" {
		m.MachineName = module
	}
	return m
}

func mapModuleVersionResult(m drupapi.ModuleVersionResult, coreVersion string) *ReleaseInfoResult {
	maint := strings.TrimSpace(m.MaintenanceStatus)
	if maint == "" {
		maint = "unknown"
	}
	res := &ReleaseInfoResult{
		Status:            m.Status,
		Module:            m.MachineName,
		Found:             m.Found,
		MaintenanceStatus: maint,
		CoreVersionFilter: coreVersion,
		Releases:          make([]ReleaseDetail, 0, len(m.Releases)),
	}
	for _, r := range m.Releases {
		tag := ""
		if r.Tag != nil {
			tag = *r.Tag
		}
		compat := ""
		if r.CoreCompatibility != nil {
			compat = *r.CoreCompatibility
		}
		date := ""
		if r.ReleaseDate != nil {
			date = *r.ReleaseDate
		}
		relTypes := r.ReleaseTypes
		if relTypes == nil {
			relTypes = []string{}
		}
		res.Releases = append(res.Releases, ReleaseDetail{
			Version:           r.Version,
			Tag:               tag,
			CoreCompatibility: compat,
			ReleaseType:       relTypes,
			Insecure:          r.Insecure,
			SecurityCovered:   r.SecurityCovered,
			Date:              date,
		})
	}
	switch res.Status {
	case "not_found":
		res.Message = fmt.Sprintf("no project found on Drupal.org for %q", res.Module)
		res.Suggestion = "check the module machine name for typos"
	case "no_releases_found":
		res.Message = fmt.Sprintf("no published releases found for %q", res.Module)
		res.Suggestion = "check the core_version filter, or the project's maintenance_status"
	default:
		res.Status = "releases_found"
		res.Message = fmt.Sprintf("%d published release(s) found for %q", len(res.Releases), res.Module)
		res.Suggestion = "pick the release whose core_compatibility matches your target Drupal major"
	}
	return res
}
