package app

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/nireneko/drup/internal/composerutil"
	"github.com/nireneko/drup/internal/drupalorg"
	drupexec "github.com/nireneko/drup/internal/exec"
	"github.com/nireneko/drup/internal/mcp"
	"github.com/nireneko/drup/internal/metrics"
	"github.com/nireneko/drup/internal/patch"
	"github.com/nireneko/drup/internal/report"
	"github.com/nireneko/drup/internal/scan"
	"os"
	"path/filepath"
	"strings"
)

func RunInit(args []string) error {
	cwd, err := getwdFn()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}

	// Check for composer.json.
	composerPath := filepath.Join(cwd, "composer.json")
	if _, err := os.Stat(composerPath); os.IsNotExist(err) {
		return fmt.Errorf("not a Drupal project: composer.json not found in %s", cwd)
	}

	// Read composer.json and check for drupal/core.
	data, err := os.ReadFile(composerPath)
	if err != nil {
		return fmt.Errorf("read composer.json: %w", err)
	}

	var composer map[string]interface{}
	if err := json.Unmarshal(data, &composer); err != nil {
		return fmt.Errorf("parse composer.json: %w", err)
	}

	require, _ := composer["require"].(map[string]interface{})
	hasCore := false
	for _, pkg := range []string{"drupal/core", "drupal/core-recommended"} {
		if _, ok := require[pkg]; ok {
			hasCore = true
			break
		}
	}
	if !hasCore {
		return fmt.Errorf("not a Drupal project: drupal/core or drupal/core-recommended not found in composer.json require")
	}

	fmt.Println("Drupal project initialized successfully.")
	return nil
}

// isScanExitOK returns true for exit codes that carry valid scan data.
// 0 = no findings, 3 = findings exist. 1, 2, >3 = real errors.
func isScanExitOK(exitCode int) bool {
	return exitCode == 0 || exitCode == 3
}

// webRootFor returns the configured docroot directory name.
func webRootFor(projectPath string) string {
	return composerutil.ReadWebRoot(projectPath)
}

// resolveDrupalRoot returns the directory holding modules/ and themes/.
// Callers pass either the project root (composer.json level) or the docroot,
// and assuming the wrong one makes a project full of custom code look empty.
func resolveDrupalRoot(path string) string {
	if webRoot := composerutil.ReadWebRoot(path); webRoot != "" {
		candidate := filepath.Join(path, webRoot)
		if info, err := os.Stat(filepath.Join(candidate, "modules")); err == nil && info.IsDir() {
			return candidate
		}
	}
	return path
}

// hasNoCustomCode returns true if both modules/custom/ and themes/custom/
// have no subdirectories (i.e., no custom modules or themes exist).
func hasNoCustomCode(projectPath string) bool {
	root := resolveDrupalRoot(projectPath)
	customModules := filepath.Join(root, "modules", "custom")
	customThemes := filepath.Join(root, "themes", "custom")
	return dirHasNoSubdirs(customModules) && dirHasNoSubdirs(customThemes)
}

// dirHasNoSubdirs returns true if the directory doesn't exist or has no subdirectories.
func dirHasNoSubdirs(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true // Directory doesn't exist → no custom code.
	}
	for _, e := range entries {
		if e.IsDir() {
			return false
		}
	}
	return true
}

// cliRun detects the environment for projectPath and runs cmd with the
// appropriate prefix. Uses --root= instead of -r for drush commands.
// Returns the same (stdout, stderr, exitCode, err) as drupexec.Run.
func cliRun(projectPath string, cmd string, args ...string) (string, string, int, error) {
	detection, err := defaultEnvDetector.Detect(projectPath, false)
	if err != nil {
		return "", "", -1, fmt.Errorf("detect environment: %w", err)
	}
	// Run from the project so container CLIs can resolve it. Without this the
	// MCP server, whose working directory is wherever the agent started it,
	// fails every ddev and lando call. Bounded by defaultExecTimeout so a
	// hanging drush/composer/rector call can't stall the (synchronous) MCP
	// request loop forever.
	ctx, cancel := context.WithTimeout(context.Background(), defaultExecTimeout)
	defer cancel()
	return drupexec.RunWithEnvCtx(ctx, projectPath, detection.CommandPrefix, cmd, args...)
}

// isContainerized reports whether commands for projectPath run inside a
// container. Host paths are meaningless there: the project is mounted at the
// container's own working directory, so binaries and config must be addressed
// relative to the project root.
func isContainerized(projectPath string) bool {
	detection, err := defaultEnvDetector.Detect(projectPath, false)
	if err != nil {
		return false
	}
	return len(detection.CommandPrefix) > 0
}

// projectRelPath returns the path to use for a file inside the project:
// relative when the command runs in a container, absolute on the host.
func projectRelPath(projectPath string, parts ...string) string {
	if isContainerized(projectPath) {
		return filepath.Join(parts...)
	}
	return filepath.Join(append([]string{projectPath}, parts...)...)
}

// drushExecError wraps a drush execution failure with command context.
func drushExecError(cmd string, args []string, exitCode int, stderr, stdout string) error {
	fullCmd := cmd + " " + strings.Join(args, " ")
	truncated := stdout
	if len(truncated) > 500 {
		truncated = truncated[:500] + "..."
	}
	if exitCode != 0 {
		return fmt.Errorf("drush command %q exited %d\nstderr: %s\nstdout: %s", fullCmd, exitCode, stderr, truncated)
	}
	return fmt.Errorf("drush command %q failed: %s\nstderr: %s\nstdout: %s", fullCmd, stderr, stderr, truncated)
}

// RunScan runs upgrade_status:checkstyle and outputs structured JSON.
func RunScan(path string) error {
	// Smart no-op bypass: skip if both custom dirs are empty.
	if hasNoCustomCode(path) {
		fmt.Fprintln(os.Stderr, "scan: no custom code found, skipping rector and custom analysis")
		result := &scan.ScanResult{
			ProjectPath: path,
			Modules:     []scan.ModuleStatus{},
			TotalErrs:   0,
		}
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal result: %w", err)
		}
		fmt.Println(string(data))
		return nil
	}

	// --format=checkstyle: the XML schema is stable, while the human-readable
	// table changes shape between upgrade_status releases. The standalone
	// upgrade_status:checkstyle command is deprecated.
	scanArgs := []string{"upgrade_status:analyze", "--all", "--format=checkstyle", "--root=" + path}
	stdout, stderr, exitCode, err := cliRun(path, "drush", scanArgs...)
	if err != nil {
		return drushExecError("drush", scanArgs, -1, err.Error(), "")
	}
	if !isScanExitOK(exitCode) {
		return drushExecError("drush", scanArgs, exitCode, stderr, stdout)
	}

	// Exit code 3 with empty stdout means drush crashed, not findings.
	if exitCode == 3 && strings.TrimSpace(stdout) == "" {
		return fmt.Errorf("drush exited with code 3 but produced no output (command: drush %s)\nstderr: %s", strings.Join(scanArgs, " "), stderr)
	}

	result, err := scan.ParseCheckstyle(strings.NewReader(stdout))
	if err != nil {
		return fmt.Errorf("parse scan output (command: drush %s): %w\nstdout (truncated): %.500s", strings.Join(scanArgs, " "), err, stdout)
	}

	result.ProjectPath = path
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal result: %w", err)
	}

	fmt.Println(string(data))
	return nil
}

// ensureRectorConfig returns the rector config path to pass on the command
// line, creating one from drupal-rector's shipped sample when the project has
// none. Rector refuses to run without a config, and drupal-rector ships the
// sample precisely to be copied into the project root.
func ensureRectorConfig(projectPath string) (string, error) {
	configFile := filepath.Join(projectPath, "rector.php")
	if _, err := os.Stat(configFile); err == nil {
		return projectRelPath(projectPath, "rector.php"), nil
	}

	sample := filepath.Join(projectPath, "vendor", "palantirnet", "drupal-rector", "rector.php")
	data, err := os.ReadFile(sample)
	source := "the drupal-rector sample"
	if err != nil {
		data = []byte(defaultRectorConfig)
		source = "drup's built-in defaults"
	}
	if err := os.WriteFile(configFile, data, 0o644); err != nil {
		return "", fmt.Errorf("write rector.php: %w", err)
	}
	fmt.Fprintf(os.Stderr, "fix: created rector.php from %s\n", source)
	return projectRelPath(projectPath, "rector.php"), nil
}

// defaultRectorConfig is used when drupal-rector ships no sample to copy.
const defaultRectorConfig = `<?php

declare(strict_types=1);

use DrupalRector\Set\Drupal10SetList;
use Rector\Config\RectorConfig;

return static function (RectorConfig $rectorConfig): void {
    $rectorConfig->sets([Drupal10SetList::DRUPAL_10]);
    $rectorConfig->fileExtensions(['php', 'module', 'theme', 'install', 'profile', 'inc', 'engine']);
    $rectorConfig->importNames(true, false);
    $rectorConfig->importShortClasses(false);
};
`

// RunFix runs drupal-rector on the target project.
func RunFix(path string) error {
	// Run rector on custom modules and themes.
	root := resolveDrupalRoot(path)
	customModules := filepath.Join(root, "modules", "custom")
	themes := filepath.Join(root, "themes")

	targets := []string{}
	for _, dir := range []string{customModules, themes} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			rel, err := filepath.Rel(path, dir)
			if err != nil || !isContainerized(path) {
				targets = append(targets, dir)
				continue
			}
			targets = append(targets, rel)
		}
	}

	if len(targets) == 0 {
		return fmt.Errorf("no custom modules or themes directories found in %s", path)
	}

	configPath, err := ensureRectorConfig(path)
	if err != nil {
		return err
	}

	args := append([]string{"process"}, targets...)
	args = append(args, "--config="+configPath)

	// Rector must run against the site's PHP, so it goes through the same
	// environment prefix as drush and composer.
	stdout, stderr, exitCode, err := cliRun(path, projectRelPath(path, "vendor", "bin", "rector"), args...)
	if err != nil {
		return fmt.Errorf("exec rector: %w", err)
	}

	fmt.Println(stdout)
	if exitCode != 0 {
		fmt.Fprintf(os.Stderr, "rector exit %d: %s\n", exitCode, stderr)
	}

	// Re-scan to show remaining errors.
	fmt.Fprintln(os.Stderr, "--- Remaining errors after fix ---")
	return RunScan(path)
}

// RunContrib checks Drupal.org for D11 compatibility of a module.
func RunContrib(module string) error {
	info, err := drupalorg.CheckRelease(module)
	if err != nil {
		return fmt.Errorf("check release: %w", err)
	}

	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal JSON: %w", err)
	}

	fmt.Println(string(data))
	return nil
}

// RunIssue extracts patch/diff/MR links from Drupal.org issues.
func RunIssue(query string) error {
	result, err := drupalorg.SearchPatches(query)
	if err != nil {
		return fmt.Errorf("search patches: %w", err)
	}

	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal JSON: %w", err)
	}

	fmt.Println(string(data))
	return nil
}

// RunReport generates JSON and markdown reports.
func RunReport(path string) error {
	// Call DoValidate to get live scan data
	result, filtered, err := doValidateFn(path, "")
	if err != nil {
		return fmt.Errorf("scan for report: %w", err)
	}

	// Populate report data from scan results
	reportData := &report.ReportData{
		ProjectPath:     path,
		TotalErrors:     len(filtered),
		Resolved:        []report.ResolvedItem{},
		Pending:         []report.PendingItem{},
		PipelineMetrics: snapshotMetrics(),
	}

	// Convert scan errors to pending items
	for _, depErr := range filtered {
		reportData.Pending = append(reportData.Pending, report.PendingItem{
			Module:          extractModuleName(depErr.File),
			Type:            string(depErr.Severity),
			Error:           depErr.Message,
			SuggestedAction: fmt.Sprintf("Fix deprecation at %s:%d", depErr.File, depErr.Line),
		})
	}

	// Use result for additional context if needed
	_ = result

	jsonData, err := report.GenerateJSON(reportData)
	if err != nil {
		return fmt.Errorf("generate JSON report: %w", err)
	}

	mdData, err := report.GenerateMarkdown(reportData)
	if err != nil {
		return fmt.Errorf("generate markdown report: %w", err)
	}

	// Write files.
	jsonPath := filepath.Join(path, "drup-report.json")
	mdPath := filepath.Join(path, "drup-report.md")

	if err := os.WriteFile(jsonPath, jsonData, 0o644); err != nil {
		return fmt.Errorf("write JSON report: %w", err)
	}
	if err := os.WriteFile(mdPath, []byte(mdData), 0o644); err != nil {
		return fmt.Errorf("write markdown report: %w", err)
	}

	fmt.Printf("Reports written to %s and %s\n", jsonPath, mdPath)
	return nil
}

// extractModuleName extracts the module name from a file path.
func extractModuleName(filePath string) string {
	parts := strings.Split(filePath, "/")
	for i, part := range parts {
		if part == "modules" && i+2 < len(parts) {
			return parts[i+2]
		}
	}
	return "unknown"
}

// snapshotMetrics returns a metrics snapshot, recovering from any panic.
func snapshotMetrics() *metrics.Metrics {
	defer func() { recover() }()
	snap := metrics.Default().Snapshot()
	return &snap
}

// mcpLockedRequested reports whether args request locked mode via
// --locked, equivalent to setting DRUP_DISABLE_MUTATIONS=1 before the
// server starts: every mutating tool call is refused regardless of session
// state for the remainder of the process lifetime.
func mcpLockedRequested(args []string) bool {
	for _, arg := range args {
		if arg == "--locked" {
			return true
		}
	}
	return false
}

// installLockedRequested reports whether args request locked mode via
// --locked for `drup install`/`drup sync`: the rendered mcp.json launches
// `drup mcp --locked` for every installed agent (specs/installer "User opts
// into locked mode").
func installLockedRequested(args []string) bool {
	for _, arg := range args {
		if arg == "--locked" {
			return true
		}
	}
	return false
}

// RunMCP starts the MCP stdio server. --locked is equivalent to setting
// DRUP_DISABLE_MUTATIONS=1: the kill switch refuses every guarded mutating
// tool call for the lifetime of this process.
func RunMCP(args []string) error {
	if mcpLockedRequested(args) {
		if err := os.Setenv("DRUP_DISABLE_MUTATIONS", "1"); err != nil {
			return fmt.Errorf("enable locked mode: %w", err)
		}
	}
	server := mcp.NewServer(os.Stdout, Version)
	WireMCPTools(server)
	return server.Run()
}

// DoValidate runs read-only Upgrade Status analysis and returns parsed results.
// Shared between CLI and MCP handlers.
func DoValidate(projectPath, module string) (*scan.ScanResult, []scan.DepError, error) {
	return doValidatePreD11(projectPath, module)
}

// doValidatePreD11 uses upgrade_status:checkstyle as the primary gate.
func doValidatePreD11(projectPath, module string) (*scan.ScanResult, []scan.DepError, error) {
	analyzeTarget := "--all"
	if module != "" {
		analyzeTarget = module
	}

	stdout, stderr, exitCode, err := cliRun(projectPath, "drush", "upgrade_status:analyze", analyzeTarget, "--format=checkstyle", "--root="+projectPath)
	if err != nil {
		return nil, nil, drushExecError("drush", []string{"upgrade_status:analyze", analyzeTarget, "--format=checkstyle", "--root=" + projectPath}, -1, err.Error(), "")
	}
	if !isScanExitOK(exitCode) {
		return nil, nil, drushExecError("drush", []string{"upgrade_status:analyze", analyzeTarget, "--format=checkstyle", "--root=" + projectPath}, exitCode, stderr, stdout)
	}

	// Exit code 3 with empty stdout means drush crashed, not findings.
	if exitCode == 3 && strings.TrimSpace(stdout) == "" {
		return nil, nil, fmt.Errorf("drush exited with code 3 but produced no output (command: drush upgrade_status:checkstyle %s --root=%s)\nstderr: %s", analyzeTarget, projectPath, stderr)
	}

	result, err := scan.ParseCheckstyle(strings.NewReader(stdout))
	if err != nil {
		return nil, nil, fmt.Errorf("parse scan output (command: drush upgrade_status:checkstyle %s --root=%s): %w\nstdout (truncated): %.500s", projectPath, analyzeTarget, err, stdout)
	}

	// Filter by module if specified.
	var filtered []scan.DepError
	for _, mod := range result.Modules {
		if module != "" && mod.Name != module {
			continue
		}
		filtered = append(filtered, mod.Errors...)
	}

	return result, filtered, nil
}

// doValidatePostD11 uses drush updb/cr/status as primary gates.
// upgrade_status:checkstyle is run as informational output only.
func doValidatePostD11(projectPath, module string) (*scan.ScanResult, []scan.DepError, error) {
	// Gate 1: drush updb -y.
	_, stderr, exitCode, err := cliRun(projectPath, "drush", "updb", "-y", "--root="+projectPath)
	if err != nil {
		return nil, nil, fmt.Errorf("drush updb: %w", err)
	}
	if exitCode != 0 {
		return nil, nil, fmt.Errorf("drush updb failed (exit %d): %s", exitCode, stderr)
	}

	// Gate 2: drush cr.
	_, stderr, exitCode, err = cliRun(projectPath, "drush", "cr", "--root="+projectPath)
	if err != nil {
		return nil, nil, fmt.Errorf("drush cr: %w", err)
	}
	if exitCode != 0 {
		return nil, nil, fmt.Errorf("drush cr failed (exit %d): %s", exitCode, stderr)
	}

	// Gate 3: drush status (must exit 0 = site bootstraps).
	_, stderr, exitCode, err = cliRun(projectPath, "drush", "status", "--root="+projectPath)
	if err != nil {
		return nil, nil, fmt.Errorf("drush status: %w", err)
	}
	if exitCode != 0 {
		return nil, nil, fmt.Errorf("site bootstrap failed: drush status exit %d: %s", exitCode, stderr)
	}

	// Informational: run upgrade_status:checkstyle but don't gate on it.
	analyzeTarget := "--all"
	if module != "" {
		analyzeTarget = module
	}
	stdout, _, analyzeExit, _ := cliRun(projectPath, "drush", "upgrade_status:analyze", analyzeTarget, "--format=checkstyle", "--root="+projectPath)

	result := &scan.ScanResult{
		ProjectPath: projectPath,
		Modules:     []scan.ModuleStatus{},
	}
	var filtered []scan.DepError

	if isScanExitOK(analyzeExit) && strings.TrimSpace(stdout) != "" {
		if parsed, err := scan.ParseCheckstyle(strings.NewReader(stdout)); err == nil {
			result = parsed
			for _, mod := range parsed.Modules {
				if module != "" && mod.Name != module {
					continue
				}
				filtered = append(filtered, mod.Errors...)
			}
		}
	}

	return result, filtered, nil
}

// RunValidate runs upgrade_status:checkstyle and outputs JSON with error count.
// Exit 0 if clean, exit 1 if errors remain.
func RunValidate(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: drup validate <path> [module]")
	}

	projectPath := args[0]
	module := ""
	if len(args) > 1 {
		module = args[1]
	}

	_, filtered, err := DoValidate(projectPath, module)
	if err != nil {
		return err
	}

	output := map[string]interface{}{
		"total_errors": len(filtered),
		"errors":       filtered,
	}
	data, _ := json.MarshalIndent(output, "", "  ")
	fmt.Println(string(data))

	if len(filtered) > 0 {
		return fmt.Errorf("validation found %d errors", len(filtered))
	}
	return nil
}

// DoApplyPatch downloads and applies a patch to the project.
// Shared between CLI and MCP handlers. composerPackage decides both where the
// patch is applied from and how it is registered in composer.json; without it
// a module patch cannot resolve its paths.
func DoApplyPatch(patchURL, projectPath, composerPackage, description string) (*patch.ApplyResult, error) {
	return patch.Apply(patchURL, projectPath, composerPackage, description)
}

// RunApplyPatch downloads and applies a patch, outputting JSON result.
func RunApplyPatch(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: drup apply-patch <url> <path> [composer-package] [description]")
	}

	patchURL := args[0]
	projectPath := args[1]
	composerPackage := ""
	if len(args) > 2 {
		composerPackage = args[2]
	}
	description := ""
	if len(args) > 3 {
		description = args[3]
	}

	result, err := DoApplyPatch(patchURL, projectPath, composerPackage, description)
	if err != nil {
		return err
	}

	data, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(data))
	return nil
}

// RunInstall detects agents and writes skill files. --locked selects locked
// mode (specs/installer "User opts into locked mode"): the installed
// mcp.json launches `drup mcp --locked` for every detected agent.
