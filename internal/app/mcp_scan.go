package app

import (
	"context"
	"encoding/json"
	"fmt"
	drupexec "github.com/nireneko/drup/internal/exec"
	"github.com/nireneko/drup/internal/scan"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func realHandlePrepareUpgradeStatus(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}

	composerPath := filepath.Join(params.ProjectPath, "composer.json")
	composerData, err := os.ReadFile(composerPath)
	if err != nil {
		return nil, fmt.Errorf("read composer.json: %w", err)
	}
	var composerJSON map[string]interface{}
	if err := json.Unmarshal(composerData, &composerJSON); err != nil {
		return nil, fmt.Errorf("parse composer.json: %w", err)
	}
	if !hasPackage(composerJSON, "drupal/upgrade_status") {
		result, requireErr := realHandleComposerRequire(json.RawMessage(fmt.Sprintf(`{"project_path":%q,"package":"drupal/upgrade_status","dev":true}`, params.ProjectPath)))
		if requireErr != nil {
			return nil, fmt.Errorf("install upgrade_status: %w", requireErr)
		}
		var response struct {
			Success bool `json:"success"`
		}
		if err := json.Unmarshal(result, &response); err != nil || !response.Success {
			return nil, fmt.Errorf("install upgrade_status failed")
		}
	}
	if err := ensureUpgradeStatusEnabled(params.ProjectPath, resolveExecTimeout("prepare_upgrade_status")); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]bool{"prepared": true})
}

// realHandlePipelineStatus summarizes the project's mutation ledger
// (specs/mutation-audit's pipeline_status Tool requirement): per-tool
// counts, total mutations, and the remaining mutation-cap headroom for
// whichever window currently applies (per-session if a matching session is
// bound, otherwise per-day). A project with no ledger yet returns zero
// counts and the full cap, never an error.
func realHandleScan(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}

	if err := requirePreparedUpgradeStatus(params.ProjectPath, resolveExecTimeout("scan")); err != nil {
		return nil, err
	}

	stdout, stderr, exitCode, err := cliRun(params.ProjectPath, "drush", "upgrade_status:analyze", "--all", "--format=checkstyle", "--root="+params.ProjectPath)
	if err != nil {
		return nil, drushExecError("drush", []string{"upgrade_status:analyze", "--all", "--format=checkstyle", "--root=" + params.ProjectPath}, -1, err.Error(), "")
	}
	if !isScanExitOK(exitCode) {
		return nil, drushExecError("drush", []string{"upgrade_status:analyze", "--all", "--format=checkstyle", "--root=" + params.ProjectPath}, exitCode, stderr, stdout)
	}

	// Exit code 3 with empty stdout means drush crashed, not findings.
	if exitCode == 3 && strings.TrimSpace(stdout) == "" {
		return nil, fmt.Errorf("drush exited with code 3 but produced no output (command: drush upgrade_status:checkstyle --all --root=%s)\nstderr: %s", params.ProjectPath, stderr)
	}

	result, err := scan.ParseCheckstyle(strings.NewReader(stdout))
	if err != nil {
		return nil, fmt.Errorf("parse scan (command: drush upgrade_status:checkstyle --all --root=%s): %w\nstdout (truncated): %.500s", params.ProjectPath, err, stdout)
	}
	result.ProjectPath = params.ProjectPath
	return json.Marshal(result)
}

func realHandleAutofix(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}

	root := resolveDrupalRoot(params.ProjectPath)
	customModules := filepath.Join(root, "modules", "custom")
	themes := filepath.Join(root, "themes")

	targets := []string{}
	for _, dir := range []string{customModules, themes} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			targets = append(targets, dir)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no custom modules or themes found in %s", params.ProjectPath)
	}

	configPath, err := ensureRectorConfig(params.ProjectPath)
	if err != nil {
		return nil, err
	}

	args2 := append([]string{"process"}, targets...)
	args2 = append(args2, "--config="+configPath)
	// Rector must run against the site's PHP, so it goes through the same
	// environment prefix as drush and composer.
	stdout, rectorStderr, rectorExit, err := cliRun(params.ProjectPath, projectRelPath(params.ProjectPath, "vendor", "bin", "rector"), args2...)
	if err != nil {
		return nil, fmt.Errorf("exec rector: %w", err)
	}
	// Rector's exit code used to be discarded, so a failed run reported an
	// empty summary and looked like success.
	if rectorExit != 0 {
		return nil, fmt.Errorf("rector exited %d: %s%.500s", rectorExit, rectorStderr, stdout)
	}

	response := map[string]interface{}{
		"rector_summary": stdout,
	}
	return json.Marshal(response)
}

func normalizeScope(scope string) (string, error) {
	switch scope {
	case "", "all":
		return "", nil
	case string(scan.ClassCustom), string(scan.ClassContrib), string(scan.ClassTheme), string(scan.ClassCore):
		return scope, nil
	default:
		return "", fmt.Errorf("invalid scope %q: use custom, contrib, theme, core or all", scope)
	}
}

func realHandleValidate(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath  string `json:"project_path"`
		Scope        string `json:"scope,omitempty"`
		Module       string `json:"module_name,omitempty"`
		File         string `json:"file,omitempty"`
		ExpectedHash string `json:"expected_hash,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if err := requirePreparedUpgradeStatus(params.ProjectPath, resolveExecTimeout("validate")); err != nil {
		return nil, err
	}

	result, filtered, err := DoValidate(params.ProjectPath, params.Module)
	if err != nil {
		return nil, err
	}

	var currentHash string
	if result != nil {
		currentHash = result.EvidenceHash()
	}

	// Fail closed on a stale scan regardless of total_errors: a caller that
	// pins expected_hash to a prior scan is asserting "nothing has changed
	// since I last looked" — if the current evidence_hash disagrees, the
	// prior total_errors (even zero) can no longer be trusted.
	if params.ExpectedHash != "" && params.ExpectedHash != currentHash {
		return nil, fmt.Errorf("validate: evidence_hash mismatch — expected %s, got %s; the scan is stale, re-run upgrade_scan/validate before trusting total_errors", params.ExpectedHash, currentHash)
	}

	// Filter by scope. Without this the tool answered a request for custom
	// code with contrib findings.
	if scope, scopeErr := normalizeScope(params.Scope); scopeErr != nil {
		return nil, scopeErr
	} else if scope != "" {
		var byScope []scan.DepError
		for _, e := range filtered {
			if string(scan.Classify(e.File)) == scope {
				byScope = append(byScope, e)
			}
		}
		filtered = byScope
	}

	// Further filter by file if specified.
	if params.File != "" {
		var byFile []scan.DepError
		for _, e := range filtered {
			if strings.Contains(e.File, params.File) {
				byFile = append(byFile, e)
			}
		}
		filtered = byFile
	}

	response := map[string]interface{}{
		"total_errors":  len(filtered),
		"errors":        filtered,
		"evidence_hash": currentHash,
	}
	return json.Marshal(response)
}

// normalizePatchPaths rewrites the absolute paths git --no-index emits into
// module-relative ones, so the patch applies from the package root with -p1
// like every other composer patch.
func realHandleComposerRequire(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
		Package     string `json:"package"`
		Dev         bool   `json:"dev"`
		NoUpdate    bool   `json:"no_update"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" || params.Package == "" {
		return nil, fmt.Errorf("project_path and package are required")
	}

	// Validate package format.
	pkgName := params.Package
	if idx := strings.Index(pkgName, ":"); idx >= 0 {
		pkgName = pkgName[:idx]
	}
	if !composerPackagePattern.MatchString(params.Package) {
		result := map[string]interface{}{
			"success":           false,
			"installed_version": "",
			"stdout":            "",
			"stderr":            fmt.Sprintf("invalid package name format: %s", params.Package),
			"exit_code":         -1,
		}
		return json.Marshal(result)
	}

	// Check composer.json exists.
	composerJSON := filepath.Join(params.ProjectPath, "composer.json")
	if _, err := os.Stat(composerJSON); os.IsNotExist(err) {
		return nil, fmt.Errorf("composer.json not found at %s", params.ProjectPath)
	}

	// Get environment prefix.
	detection, err := defaultEnvDetector.Detect(params.ProjectPath, false)
	if err != nil {
		return nil, err
	}

	// Dry-run first.
	dryArgs := []string{"require", "--dry-run", params.Package}
	if params.Dev {
		dryArgs = append(dryArgs, "--dev")
	}
	if params.NoUpdate {
		dryArgs = append(dryArgs, "--no-update")
	}
	dryCtx, dryCancel := context.WithTimeout(context.Background(), resolveExecTimeout("composer_require"))
	defer dryCancel()
	_, dryStderr, dryExit, err := drupexec.RunWithEnvCtx(dryCtx, params.ProjectPath, detection.CommandPrefix, "composer", dryArgs...)
	if err != nil {
		return nil, fmt.Errorf("exec composer dry-run: %w", err)
	}
	if dryExit != 0 {
		result := map[string]interface{}{
			"success":           false,
			"installed_version": "",
			"stdout":            "",
			"stderr":            dryStderr,
			"exit_code":         dryExit,
		}
		return json.Marshal(result)
	}

	// Actual require.
	realArgs := []string{"require", params.Package}
	if params.Dev {
		realArgs = append(realArgs, "--dev")
	}
	if params.NoUpdate {
		realArgs = append(realArgs, "--no-update")
	}
	realCtx, realCancel := context.WithTimeout(context.Background(), resolveExecTimeout("composer_require"))
	defer realCancel()
	stdout, stderr, exitCode, err := drupexec.RunWithEnvCtx(realCtx, params.ProjectPath, detection.CommandPrefix, "composer", realArgs...)
	if err != nil {
		return nil, fmt.Errorf("exec composer require: %w", err)
	}

	// Parse installed version from output.
	installedVersion := parseInstalledVersion(stdout, pkgName)

	result := map[string]interface{}{
		"success":           exitCode == 0,
		"installed_version": installedVersion,
		"stdout":            stdout,
		"stderr":            stderr,
		"exit_code":         exitCode,
	}
	return json.Marshal(result)
}

func parseInstalledVersion(output, pkgName string) string {
	// Look for "Installing vendor/package (version)" or "Upgrading vendor/package (version)".
	for _, prefix := range []string{"Installing ", "Upgrading "} {
		idx := strings.Index(output, prefix+pkgName+" (")
		if idx >= 0 {
			start := idx + len(prefix) + len(pkgName) + 2
			end := strings.Index(output[start:], ")")
			if end >= 0 {
				return output[start : start+end]
			}
		}
	}
	return ""
}

func realHandleDrushExec(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string   `json:"project_path"`
		Command     string   `json:"command"`
		Args        []string `json:"args"`
		Format      string   `json:"format"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" || params.Command == "" {
		return nil, fmt.Errorf("project_path and command are required")
	}

	// Check blocklist against the alias-normalized canonical command name.
	if drushBlocklist[normalizeDrushCommand(params.Command)] {
		result := map[string]interface{}{
			"success":   false,
			"output":    "",
			"stderr":    fmt.Sprintf("command '%s' is blocked for safety", params.Command),
			"exit_code": -1,
		}
		return json.Marshal(result)
	}

	// Check shell metacharacters in command.
	if shellMetacharPattern.MatchString(params.Command) {
		result := map[string]interface{}{
			"success":   false,
			"output":    "",
			"stderr":    "command contains shell metacharacters",
			"exit_code": -1,
		}
		return json.Marshal(result)
	}

	// Check shell metacharacters in args.
	for _, arg := range params.Args {
		if shellMetacharPattern.MatchString(arg) {
			result := map[string]interface{}{
				"success":   false,
				"output":    "",
				"stderr":    fmt.Sprintf("argument '%s' contains shell metacharacters", arg),
				"exit_code": -1,
			}
			return json.Marshal(result)
		}
	}

	// Get environment prefix.
	detection, err := defaultEnvDetector.Detect(params.ProjectPath, false)
	if err != nil {
		return nil, err
	}

	// Build command args.
	cmdArgs := []string{params.Command}
	cmdArgs = append(cmdArgs, params.Args...)
	cmdArgs = append(cmdArgs, "--root="+params.ProjectPath)
	if params.Format != "" {
		cmdArgs = append(cmdArgs, "--format="+params.Format)
	}

	drushCtx, drushCancel := context.WithTimeout(context.Background(), resolveExecTimeout("drush_exec"))
	defer drushCancel()
	stdout, stderr, exitCode, err := drupexec.RunWithEnvCtx(drushCtx, params.ProjectPath, detection.CommandPrefix, "drush", cmdArgs...)
	if err != nil {
		return nil, fmt.Errorf("exec drush: %w", err)
	}

	// Parse JSON output if format is json.
	var output interface{} = stdout
	if params.Format == "json" {
		var parsed interface{}
		if jsonErr := json.Unmarshal([]byte(stdout), &parsed); jsonErr == nil {
			output = parsed
		} else {
			if stderr != "" {
				stderr += "\n"
			}
			stderr += "warning: failed to parse JSON output"
		}
	}

	result := map[string]interface{}{
		"success":   exitCode == 0,
		"output":    output,
		"stderr":    stderr,
		"exit_code": exitCode,
	}
	return json.Marshal(result)
}

func realHandleUpgradeScan(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
		Scope       string `json:"scope"`
		Module      string `json:"module"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}

	// Check for path traversal.
	if strings.Contains(params.ProjectPath, "..") {
		return nil, fmt.Errorf("project_path must not contain '..' segments")
	}

	upgradeScanTimeout := resolveExecTimeout("upgrade_scan")
	if err := requirePreparedUpgradeStatus(params.ProjectPath, upgradeScanTimeout); err != nil {
		return nil, err
	}
	detection, err := defaultEnvDetector.Detect(params.ProjectPath, false)
	if err != nil {
		return nil, err
	}

	// Run analysis. "--all" is a flag; passing a bare "all" makes
	// upgrade_status look for a project by that name and report nothing.
	analyzeTarget := "--all"
	if params.Module != "" {
		analyzeTarget = params.Module
	}
	analyzeArgs := []string{"upgrade_status:analyze", analyzeTarget, "--format=checkstyle", "--root=" + params.ProjectPath}
	analyzeCtx, analyzeCancel := context.WithTimeout(context.Background(), upgradeScanTimeout)
	analyzeStdout, analyzeStderr, analyzeExit, analyzeErr := drupexec.RunWithEnvCtx(analyzeCtx, params.ProjectPath, detection.CommandPrefix, "drush", analyzeArgs...)
	analyzeCancel()
	if analyzeErr != nil {
		return nil, drushExecError("drush", analyzeArgs, -1, analyzeErr.Error(), "")
	}

	// Parse results.
	scanResult, parseErr := scan.ParseCheckstyle(strings.NewReader(analyzeStdout))

	// Filter by scope if specified.
	scope, scopeErr := normalizeScope(params.Scope)
	if scopeErr != nil {
		return nil, scopeErr
	}
	var modules []interface{}
	totalErrors := 0
	if parseErr == nil && scanResult != nil {
		for _, mod := range scanResult.Modules {
			if scope != "" && string(mod.Type) != scope {
				continue
			}
			modules = append(modules, map[string]interface{}{
				"name":     mod.Name,
				"category": string(mod.Type),
				"errors":   len(mod.Errors),
			})
			totalErrors += len(mod.Errors)
		}
	}

	if modules == nil {
		modules = []interface{}{}
	}

	// Handle partial results.
	if analyzeExit != 0 && parseErr != nil {
		result := map[string]interface{}{
			"total_errors":             0,
			"modules":                  modules,
			"upgrade_status_installed": true,
			"upgrade_status_enabled":   true,
			"warning":                  "partial results: " + analyzeStderr,
		}
		return json.Marshal(result)
	}

	result := map[string]interface{}{
		"total_errors":             totalErrors,
		"modules":                  modules,
		"upgrade_status_installed": true,
		"upgrade_status_enabled":   true,
	}
	return json.Marshal(result)
}

func hasPackage(composerJSON map[string]interface{}, pkg string) bool {
	for _, section := range []string{"require", "require-dev"} {
		if deps, ok := composerJSON[section].(map[string]interface{}); ok {
			if _, exists := deps[pkg]; exists {
				return true
			}
		}
	}
	return false
}

func requirePreparedUpgradeStatus(projectPath string, timeout time.Duration) error {
	if _, err := os.Stat(projectPath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("project path not found: %s", projectPath)
		}
		return err
	}
	composerData, err := os.ReadFile(filepath.Join(projectPath, "composer.json"))
	if err != nil {
		return fmt.Errorf("run prepare_upgrade_status before analysis: read composer.json: %w", err)
	}
	var composerJSON map[string]interface{}
	if err := json.Unmarshal(composerData, &composerJSON); err != nil {
		return fmt.Errorf("run prepare_upgrade_status before analysis: parse composer.json: %w", err)
	}
	if !hasPackage(composerJSON, "drupal/upgrade_status") {
		return fmt.Errorf("Upgrade Status is not installed; run prepare_upgrade_status before analysis")
	}
	detection, err := defaultEnvDetector.Detect(projectPath, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	stdout, _, exitCode, err := drupexec.RunWithEnvCtx(ctx, projectPath, detection.CommandPrefix, "drush", "pm:list", "--status=enabled", "--format=json", "--root="+projectPath)
	if err != nil || exitCode != 0 {
		return fmt.Errorf("Upgrade Status is not enabled; run prepare_upgrade_status before analysis")
	}
	var enabled map[string]interface{}
	if json.Unmarshal([]byte(stdout), &enabled) != nil || enabled["upgrade_status"] == nil {
		return fmt.Errorf("Upgrade Status is not enabled; run prepare_upgrade_status before analysis")
	}
	return nil
}

// ensureUpgradeStatusEnabled checks if upgrade_status is enabled and enables it
// if present in composer.json but not enabled. Returns an error if the module
// is not installed or if enabling fails. timeout bounds each drush call —
// callers pass their own resolveExecTimeout(toolName) result so a caller with
// a longer override (e.g. "upgrade_scan") is not silently clamped down to the
// flat default.
func ensureUpgradeStatusEnabled(projectPath string, timeout time.Duration) error {
	detection, err := defaultEnvDetector.Detect(projectPath, false)
	if err != nil {
		return err
	}

	run := func(args ...string) (string, string, int, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		return drupexec.RunWithEnvCtx(ctx, projectPath, detection.CommandPrefix, "drush", args...)
	}

	// 1. Check composer.json for upgrade_status.
	composerPath := filepath.Join(projectPath, "composer.json")
	composerData, err := os.ReadFile(composerPath)
	if err != nil {
		return fmt.Errorf("read composer.json: %w", err)
	}
	var composerJSON map[string]interface{}
	if err := json.Unmarshal(composerData, &composerJSON); err != nil {
		return fmt.Errorf("parse composer.json: %w", err)
	}
	if !hasPackage(composerJSON, "drupal/upgrade_status") {
		return fmt.Errorf("upgrade_status is not installed; run composer require drupal/upgrade_status first")
	}

	// 2. Check pm:list --status=enabled.
	pmListArgs := []string{"pm:list", "--status=enabled", "--format=json", "--root=" + projectPath}
	pmStdout, _, pmExit, _ := run(pmListArgs...)
	if pmExit == 0 {
		var pmData map[string]interface{}
		if json.Unmarshal([]byte(pmStdout), &pmData) == nil {
			if _, ok := pmData["upgrade_status"]; ok {
				return nil // already enabled
			}
		}
	}

	// 3. Auto-enable sequence: config:delete → drush en → drush cr.
	cdArgs := []string{"config:delete", "update.settings", "--root=" + projectPath}
	_, _, _, _ = run(cdArgs...)

	enArgs := []string{"en", "upgrade_status", "-y", "--root=" + projectPath}
	_, enStderr, enExit, enErr := run(enArgs...)
	if enErr != nil {
		return fmt.Errorf("enable upgrade_status: %w", enErr)
	}
	if enExit != 0 {
		return fmt.Errorf("enable upgrade_status failed (exit %d): %s", enExit, enStderr)
	}

	crArgs := []string{"cr", "--root=" + projectPath}
	_, _, _, _ = run(crArgs...)
	return nil
}
