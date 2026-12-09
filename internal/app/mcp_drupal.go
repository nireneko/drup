package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nireneko/drup/internal/coreupgrade"
	"github.com/nireneko/drup/internal/drupalorg"
	"github.com/nireneko/drup/internal/drupapi"
	"github.com/nireneko/drup/internal/envdetect"
	"github.com/nireneko/drup/internal/semver"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func realHandleContribCheck(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Module string `json:"module_machine_name"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}

	info, err := drupalorg.CheckRelease(params.Module)
	if err != nil {
		return nil, err
	}
	return json.Marshal(info)
}

func realHandleIssuePatches(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		IssueNID string `json:"issue_nid,omitempty"`
		Module   string `json:"module_name,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}

	query := params.Module
	if params.IssueNID != "" {
		query = params.IssueNID
	}
	if query == "" {
		return nil, fmt.Errorf("module_name or issue_nid required")
	}

	result, err := drupalorg.SearchPatches(query)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func realHandleContribUpgradePath(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Module           string `json:"module_machine_name"`
		CurrentDrupalVer string `json:"current_drupal_version"`
		TargetDrupalVer  string `json:"target_drupal_version"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if !moduleNamePattern.MatchString(params.Module) {
		return nil, fmt.Errorf("invalid module machine name: %s", params.Module)
	}
	if params.CurrentDrupalVer == "" || params.TargetDrupalVer == "" {
		return nil, fmt.Errorf("current_drupal_version and target_drupal_version are required")
	}

	rec, err := drupalorg.UpgradePath(params.Module, params.CurrentDrupalVer, params.TargetDrupalVer)
	if err != nil {
		return nil, err
	}
	return json.Marshal(rec)
}

func realHandleModuleReleaseInfo(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Module      string `json:"module_machine_name"`
		CoreVersion string `json:"core_version,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if !moduleNamePattern.MatchString(params.Module) {
		return nil, fmt.Errorf("invalid module machine name: %s", params.Module)
	}
	if params.CoreVersion != "" && drupalorg.MajorFromVersion(params.CoreVersion) == 0 {
		return nil, fmt.Errorf("invalid core_version: %s", params.CoreVersion)
	}

	result, err := drupalorg.ModuleReleaseInfo(params.Module, params.CoreVersion)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func realHandleContribUpgradeHistory(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Module      string `json:"module_machine_name"`
		FromVersion string `json:"from_version"`
		FromCore    string `json:"from_core,omitempty"`
		ToCore      string `json:"to_core,omitempty"`
		Limit       int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if !moduleNamePattern.MatchString(params.Module) {
		return nil, fmt.Errorf("invalid module machine name: %s", params.Module)
	}
	if strings.TrimSpace(params.FromVersion) == "" {
		return nil, fmt.Errorf("from_version is required")
	}

	resp, err := drupalorg.GetUpgradeHistory(params.Module, params.FromVersion, params.FromCore, params.ToCore, params.Limit)
	if err != nil {
		if errors.Is(err, drupapi.ErrNoAPIKey) {
			return json.Marshal(map[string]any{
				"status":   "unavailable",
				"reason":   "drup_api key not configured; run 'drup auth set-key drup_api' to enable upgrade history",
				"module":   params.Module,
				"total":    0,
				"upgrades": []any{},
			})
		}
		return json.Marshal(map[string]any{
			"status":   "unavailable",
			"reason":   err.Error(),
			"module":   params.Module,
			"total":    0,
			"upgrades": []any{},
		})
	}
	return json.Marshal(resp)
}

func realHandleContribReportUpgrade(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Module      string  `json:"module_machine_name"`
		FromVersion string  `json:"from_version"`
		ToVersion   string  `json:"to_version"`
		FromCore    string  `json:"from_core"`
		ToCore      string  `json:"to_core"`
		Status      string  `json:"status"`
		Notes       *string `json:"notes,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if !moduleNamePattern.MatchString(params.Module) {
		return nil, fmt.Errorf("invalid module machine name: %s", params.Module)
	}
	rec, err := drupalorg.ReportModuleUpgrade(drupapi.CreateUpgradeRequest{
		MachineName: params.Module,
		FromVersion: params.FromVersion,
		ToVersion:   params.ToVersion,
		FromCore:    params.FromCore,
		ToCore:      params.ToCore,
		Status:      params.Status,
		Notes:       params.Notes,
	})
	if err != nil {
		return json.Marshal(map[string]any{
			"status": "skipped",
			"reason": err.Error(),
			"module": params.Module,
		})
	}
	return json.Marshal(rec)
}

func realHandleCustomCompatFix(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath   string `json:"project_path"`
		TargetVersion string `json:"target_version,omitempty"`
		DryRun        bool   `json:"dry_run,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}
	target := params.TargetVersion
	if target == "" {
		target = "11"
	}

	result, err := BumpCustomCoreCompat(params.ProjectPath, target, params.DryRun)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func realHandleContribAllowLenient(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string   `json:"project_path"`
		Packages    []string `json:"packages"`
		DryRun      bool     `json:"dry_run,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}

	result, err := AllowLenient(params.ProjectPath, params.Packages, params.DryRun)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func realHandleContribCompatPatch(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath     string `json:"project_path"`
		Module          string `json:"module_machine_name"`
		TargetVersion   string `json:"target_version,omitempty"`
		DryRun          bool   `json:"dry_run,omitempty"`
		DeclarationOnly bool   `json:"declaration_only,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" || params.Module == "" {
		return nil, fmt.Errorf("project_path and module_machine_name are required")
	}
	target := params.TargetVersion
	if target == "" {
		target = "11"
	}

	result, err := PatchContribForCore(params.ProjectPath, params.Module, target, params.DryRun, params.DeclarationOnly)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func realHandleModuleInfo(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Module             string `json:"module_machine_name"`
		IncludeMaintainers bool   `json:"include_maintainers"`
		IncludeDeps        bool   `json:"include_dependencies"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if !moduleNamePattern.MatchString(params.Module) {
		return nil, fmt.Errorf("invalid module machine name: %s", params.Module)
	}

	meta, err := drupalorg.ModuleInfo(params.Module)
	if err != nil {
		return nil, err
	}

	if !params.IncludeMaintainers {
		meta.Maintainers = []string{}
	}

	return json.Marshal(meta)
}

// versionMatrixData holds static Drupal/PHP compatibility data.
var versionMatrixData = map[string]struct {
	PHPMin         string `json:"minimum"`
	PHPRecommended string `json:"recommended"`
	SupportedUntil string `json:"supported_until"`
	NextMajor      string `json:"next_major"`
}{
	"9":  {PHPMin: "7.3", PHPRecommended: "8.1", SupportedUntil: "2024-06", NextMajor: "10"},
	"10": {PHPMin: "8.1", PHPRecommended: "8.3", SupportedUntil: "2026-06", NextMajor: "11"},
	"11": {PHPMin: "8.3", PHPRecommended: "8.4", SupportedUntil: "TBA", NextMajor: ""},
}

var phpVersionPattern = regexp.MustCompile(`^\d+\.\d+$`)

func realHandleDrupalVersionMatrix(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		DrupalVersion string `json:"drupal_version"`
		PHPVersion    string `json:"php_version"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}

	// If drupal_version provided, look up directly.
	if params.DrupalVersion != "" {
		entry, ok := versionMatrixData[params.DrupalVersion]
		if !ok {
			return nil, fmt.Errorf("unknown Drupal version: %s", params.DrupalVersion)
		}
		result := map[string]interface{}{
			"drupal_version": params.DrupalVersion,
			"php_requirements": map[string]string{
				"minimum":     entry.PHPMin,
				"recommended": entry.PHPRecommended,
			},
			"supported_until": entry.SupportedUntil,
			"upgrade_path": map[string]string{
				"next_major": entry.NextMajor,
			},
		}
		return json.Marshal(result)
	}

	// If php_version provided, find compatible Drupal versions.
	if params.PHPVersion != "" {
		if !phpVersionPattern.MatchString(params.PHPVersion) {
			return nil, fmt.Errorf("invalid php_version format: %s", params.PHPVersion)
		}
		// Find the latest Drupal version compatible with this PHP version.
		var latestVersion string
		var latestParsed semver.Version
		var latestEntry struct {
			PHPMin         string
			PHPRecommended string
			SupportedUntil string
			NextMajor      string
		}
		for ver, entry := range versionMatrixData {
			parsedVersion, parseErr := semver.Parse(ver)
			if parseErr != nil {
				return nil, fmt.Errorf("parse Drupal matrix version %q: %w", ver, parseErr)
			}
			if isPHPCompatible(params.PHPVersion, entry.PHPMin, entry.PHPRecommended) {
				if latestVersion == "" || parsedVersion.Compare(latestParsed) > 0 {
					latestVersion = ver
					latestParsed = parsedVersion
					latestEntry = struct {
						PHPMin         string
						PHPRecommended string
						SupportedUntil string
						NextMajor      string
					}{entry.PHPMin, entry.PHPRecommended, entry.SupportedUntil, entry.NextMajor}
				}
			}
		}
		if latestVersion == "" {
			return nil, fmt.Errorf("no Drupal version compatible with PHP %s", params.PHPVersion)
		}
		result := map[string]interface{}{
			"drupal_version": latestVersion,
			"php_requirements": map[string]string{
				"minimum":     latestEntry.PHPMin,
				"recommended": latestEntry.PHPRecommended,
			},
			"supported_until": latestEntry.SupportedUntil,
			"upgrade_path": map[string]string{
				"next_major": latestEntry.NextMajor,
			},
		}
		return json.Marshal(result)
	}

	// Neither provided — return full matrix.
	var matrix []interface{}
	for ver, entry := range versionMatrixData {
		matrix = append(matrix, map[string]interface{}{
			"drupal_version": ver,
			"php_requirements": map[string]string{
				"minimum":     entry.PHPMin,
				"recommended": entry.PHPRecommended,
			},
			"supported_until": entry.SupportedUntil,
			"upgrade_path": map[string]string{
				"next_major": entry.NextMajor,
			},
		})
	}
	return json.Marshal(map[string]interface{}{"matrix": matrix})
}

func isPHPCompatible(phpVer, phpMin, phpRecommended string) bool {
	v, err := semver.Parse(phpVer)
	if err != nil {
		return false
	}
	return semver.Satisfies(v, ">="+phpMin)
}

// --- Core upgrade + patch reconcile tool handlers ---

func realHandleCoreUpgradeCheck(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
		TargetMajor int    `json:"target_major,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	resolvedPath, err := coreupgrade.ValidateProjectPath(params.ProjectPath)
	if err != nil {
		return nil, err
	}
	params.ProjectPath = resolvedPath

	detection, err := defaultEnvDetector.Detect(params.ProjectPath, false)
	if err != nil {
		return nil, err
	}
	if detection.Environment == envdetect.EnvUnsupported {
		result := map[string]interface{}{
			"current_version":        "",
			"next_version":           "",
			"composer_patch_preview": "",
			"supported":              false,
		}
		return json.Marshal(result)
	}

	currentVersion, err := coreCurrentVersion(params.ProjectPath)
	if err != nil {
		return nil, err
	}

	check, err := coreupgrade.NextMajor(currentVersion)
	if err != nil {
		return nil, err
	}
	if check.Available {
		if _, err := buildCoreUpgradePlan(params.ProjectPath, check.NextVersion); err != nil {
			return nil, fmt.Errorf("plan core upgrade: %w", err)
		}
	}
	if params.TargetMajor != 0 {
		if _, err := buildCoreUpgradePlan(params.ProjectPath, fmt.Sprintf("%d", params.TargetMajor)); err != nil {
			return nil, fmt.Errorf("plan requested core upgrade: %w", err)
		}
	}

	preview := ""
	if check.Available {
		composerData, rerr := os.ReadFile(filepath.Join(params.ProjectPath, "composer.json"))
		if rerr != nil {
			return nil, fmt.Errorf("read composer.json: %w", rerr)
		}
		diff, _, perr := coreupgrade.PreviewComposerPatch(composerData, check.Constraint)
		if perr != nil {
			return nil, perr
		}
		preview = diff
	}

	result := map[string]interface{}{
		"current_version":        currentVersion,
		"next_version":           check.NextVersion,
		"composer_patch_preview": preview,
		"supported":              true,
	}
	return json.Marshal(result)
}

// coreCurrentVersion resolves the installed drupal/core version: prefers
// composer.lock's exact pinned version, falling back to the composer.json
// require constraint when no lock file is present.
func coreCurrentVersion(projectPath string) (string, error) {
	if data, err := os.ReadFile(filepath.Join(projectPath, "composer.lock")); err == nil {
		var lock struct {
			Packages []struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"packages"`
		}
		if json.Unmarshal(data, &lock) == nil {
			for _, p := range lock.Packages {
				if p.Name == drupalCorePackageName {
					return strings.TrimPrefix(p.Version, "v"), nil
				}
			}
		}
	}

	data, err := os.ReadFile(filepath.Join(projectPath, "composer.json"))
	if err != nil {
		return "", fmt.Errorf("read composer.json: %w", err)
	}
	var doc struct {
		Require map[string]string `json:"require"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("parse composer.json: %w", err)
	}
	for _, key := range []string{"drupal/core-recommended", drupalCorePackageName} {
		if v, ok := doc.Require[key]; ok {
			return v, nil
		}
	}
	return "", fmt.Errorf("drupal/core not found in composer.json or composer.lock")
}

// drupalCorePackageName is the composer package name for Drupal core itself.
const drupalCorePackageName = "drupal/core"

func realHandleCoreUpgradeApply(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath   string `json:"project_path"`
		TargetVersion string `json:"target_version"`
		TargetMajor   int    `json:"target_major,omitempty"`
		DryRun        bool   `json:"dry_run"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}
	if params.TargetMajor < 0 {
		return nil, fmt.Errorf("target_major must be positive")
	}
	if params.TargetMajor != 0 {
		if params.TargetVersion != "" {
			versionMajor, err := coreupgrade.MajorVersion(params.TargetVersion)
			if err != nil {
				return nil, fmt.Errorf("parse target_version: %w", err)
			}
			if versionMajor != params.TargetMajor {
				return nil, fmt.Errorf("target_version major %d does not match target_major %d", versionMajor, params.TargetMajor)
			}
		}
		params.TargetVersion = fmt.Sprintf("%d", params.TargetMajor)
	}
	if params.TargetVersion == "" {
		return nil, fmt.Errorf("target_version or target_major is required")
	}

	// allow_dirty is CLI-only (drup upgrade-core --allow-dirty per proposal
	// decision 3); the MCP surface never accepts a dirty-tree override, so
	// allowDirty is always false here regardless of what the caller sends —
	// closing the schema-undocumented-argument backdoor (G4/G5/S2).
	plan, err := buildCoreUpgradePlan(params.ProjectPath, params.TargetVersion)
	if err != nil {
		return nil, fmt.Errorf("plan core upgrade: %w", err)
	}
	result, err := coreupgrade.ApplyPlan(params.ProjectPath, plan, params.DryRun, false, false)
	if err != nil {
		return nil, err
	}

	response := map[string]interface{}{
		"success":             result.Success,
		"report":              result.Report,
		"rollback_checkpoint": result.RollbackCheckpoint,
		"stderr":              result.Stderr,
	}
	return json.Marshal(response)
}
