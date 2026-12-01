package app

import (
	"encoding/json"
	"fmt"
	"github.com/nireneko/drup/internal/coreupgrade"
	"github.com/nireneko/drup/internal/semver"
	"os"
	"path/filepath"
	"strings"
)

type UpgradeCoreResult struct {
	CurrentConstraint string `json:"current_constraint"`
	TargetConstraint  string `json:"target_constraint"`
	DryRun            bool   `json:"dry_run"`
	Backup            string `json:"backup,omitempty"`
	Checkpoint        string `json:"checkpoint,omitempty"`
	ComposerExit      int    `json:"composer_exit,omitempty"`
	DrushUpdbExit     int    `json:"drush_updb_exit,omitempty"`
	VerifiedVersion   string `json:"verified_version,omitempty"`
	Success           bool   `json:"success"`
	AlreadyAtTarget   bool   `json:"already_at_target,omitempty"`
}

// RunUpgradeCore performs a deterministic Drupal core version upgrade.
// It parses target version + --dry-run flag, calls coreupgrade.Apply,
// then runs composer require, drush updb, and drush status verify.
func RunUpgradeCore(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: drup upgrade-core <target-version> [--dry-run]")
	}

	targetVersion := ""
	dryRun := false
	allowDirty := false
	for _, arg := range args {
		switch {
		case arg == "--dry-run":
			dryRun = true
		case arg == "--allow-dirty":
			allowDirty = true
		case strings.HasPrefix(arg, "-"):
			continue
		default:
			if targetVersion == "" {
				targetVersion = arg
			}
		}
	}

	if targetVersion == "" {
		return fmt.Errorf("usage: drup upgrade-core <target-version> [--dry-run]")
	}

	cwd, err := getwdFn()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}

	// Validate project path (security: absolute path, no traversal,
	// symlink-resolved) and use the resolved path from here on, so the CLI
	// and the MCP core_upgrade_check/core_upgrade_apply tools always agree
	// on the same canonical project root for a symlinked path.
	resolvedCwd, err := coreupgrade.ValidateProjectPath(cwd)
	if err != nil {
		return err
	}
	cwd = resolvedCwd

	composerPath := filepath.Join(cwd, "composer.json")
	composerData, err := os.ReadFile(composerPath)
	if err != nil {
		return fmt.Errorf("composer.json not found in %s: %w", cwd, err)
	}

	// Parse current constraint.
	var composerDoc map[string]json.RawMessage
	if err := json.Unmarshal(composerData, &composerDoc); err != nil {
		return fmt.Errorf("parse composer.json: %w", err)
	}
	var require map[string]string
	if raw, ok := composerDoc["require"]; ok {
		json.Unmarshal(raw, &require)
	}

	currentConstraint := ""
	for _, pkg := range []string{"drupal/core-recommended", "drupal/core"} {
		if c, ok := require[pkg]; ok {
			currentConstraint = c
			break
		}
	}

	plan, err := buildCoreUpgradePlan(cwd, targetVersion)
	if err != nil {
		return fmt.Errorf("plan core upgrade: %w", err)
	}
	targetMajor := int(plan.Target)
	targetConstraint := fmt.Sprintf("^%d.0", targetMajor)

	result := &UpgradeCoreResult{
		CurrentConstraint: currentConstraint,
		TargetConstraint:  targetConstraint,
		DryRun:            dryRun,
	}
	// The typed planner is authoritative for the declared Composer state. A
	// no-op must return before every effect, including clean-tree checks,
	// backups, Composer and Drush. String spelling (for example ^11 versus
	// ^11.0) is deliberately irrelevant because the plan compares majors.
	if plan.NoOp() {
		result.AlreadyAtTarget = true
		result.Success = true
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println("already at target version")
		fmt.Println(string(data))
		return nil
	}

	// Check for clean working tree (unless dry-run).
	if !dryRun && !allowDirty {
		clean, dirtyFiles, err := isCleanFn(cwd)
		if err != nil {
			return fmt.Errorf("check git status: %w", err)
		}
		// drup's own artifacts do not count: the earlier stages of the very
		// pipeline that leads here write rector fixes, compatibility
		// declarations and a backup directory, and refusing on those made the
		// command unusable in the sequence it belongs to.
		dirtyFiles = withoutDrupArtifacts(dirtyFiles)
		if !clean && len(dirtyFiles) > 0 {
			return fmt.Errorf("working tree has %d uncommitted changes; commit or stash them, or pass --allow-dirty to upgrade on top of them: %s",
				len(dirtyFiles), summarizePaths(dirtyFiles, 8))
		}
	}

	// Call coreupgrade.Apply for the composer.json mutation.
	applyResult, err := coreupgrade.ApplyPlan(cwd, plan, dryRun, allowDirty, false)
	if err != nil {
		return fmt.Errorf("core upgrade apply: %w", err)
	}
	if !applyResult.Success {
		if applyResult.RollbackCheckpoint == "" && !dryRun {
			return fmt.Errorf("core upgrade failed: %s", applyResult.Report)
		}
		if applyResult.RollbackCheckpoint != "" {
			return fmt.Errorf("core upgrade failed (checkpoint: %s): %s", applyResult.RollbackCheckpoint, applyResult.Report)
		}
	}

	result.Checkpoint = applyResult.RollbackCheckpoint
	result.Backup = "composer.json.bak"

	if dryRun {
		result.Success = true
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(data))
		return nil
	}

	// Create backup (kept on failure for rollback, removed on success).
	backupPath := composerPath + ".bak"
	if err := os.WriteFile(backupPath, composerData, 0o644); err != nil {
		return fmt.Errorf("write composer.json backup: %w", err)
	}

	// Authorize the composer plugins the new major pulls in. Drupal 11 brings
	// Symfony 7, whose symfony/runtime is a plugin: resolution succeeds and
	// then the install dies on an unauthorized plugin, which every 10 to 11
	// upgrade would hit.
	for _, plugin := range corePlugins {
		if _, stderr, exitCode, err := cliRun(cwd, "composer", "config", "--no-plugins", "allow-plugins."+plugin, "true"); err != nil {
			return fmt.Errorf("allow %s: %w", plugin, err)
		} else if exitCode != 0 {
			return fmt.Errorf("allow %s failed (exit %d): %s", plugin, exitCode, stderr)
		}
	}

	// Disable advisory blocking before require.
	_, stderr, exitCode, err := cliRun(cwd, "composer", "config", "policy.advisories.block", "false")
	if err != nil {
		return fmt.Errorf("composer config failed: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("composer config failed (exit %d): %s", exitCode, stderr)
	}

	// Run composer require with -W and --no-update.
	// Every core package moves together. Leaving drupal/core-dev on the old
	// major made composer reject the whole set: it is required by the same
	// project and pins the previous core.
	composerArgs := []string{
		"require",
		fmt.Sprintf("drupal/core-recommended:%s", targetConstraint),
		fmt.Sprintf("drupal/core-composer-scaffold:%s", targetConstraint),
		fmt.Sprintf("drupal/core-project-message:%s", targetConstraint),
		"-W",
		"--no-update",
	}
	devArgs := []string{
		"require", "--dev",
		fmt.Sprintf("drupal/core-dev:%s", targetConstraint),
		"-W",
		"--no-update",
	}
	_, stderr, exitCode, err = cliRun(cwd, "composer", composerArgs...)
	if err != nil {
		return fmt.Errorf("composer not found or failed: %w", err)
	}
	result.ComposerExit = exitCode
	if exitCode != 0 {
		return fmt.Errorf("composer require failed (exit %d): %s", exitCode, stderr)
	}

	// core-dev only when the project actually uses it.
	if hasComposerPackage(composerData, "drupal/core-dev") {
		_, stderr, exitCode, err = cliRun(cwd, "composer", devArgs...)
		if err != nil {
			return fmt.Errorf("composer require --dev failed: %w", err)
		}
		if exitCode != 0 {
			return fmt.Errorf("composer require drupal/core-dev failed (exit %d): %s", exitCode, stderr)
		}
	}

	// Run composer update -W for full dependency resolution.
	_, stderr, exitCode, err = cliRun(cwd, "composer", "update", "-W")
	if err != nil {
		restoreComposerJSON(composerPath, backupPath)
		return fmt.Errorf("composer update failed: %w", err)
	}
	if exitCode != 0 {
		// Leaving composer.json on the new constraint with an unchanged lock
		// is a half-upgraded state that the next run then read as "already at
		// target" and reported as success.
		restoreComposerJSON(composerPath, backupPath)
		return fmt.Errorf("composer update failed (exit %d), composer.json restored: %s", exitCode, stderr)
	}

	// Run drush updb.
	_, stderr, exitCode, err = cliRun(cwd, "drush", "updb", "-y", "--root="+cwd)
	if err != nil {
		return fmt.Errorf("drush not found or failed: %w", err)
	}
	result.DrushUpdbExit = exitCode
	if exitCode != 0 {
		return fmt.Errorf("drush updb failed (checkpoint: %s, exit %d): %s", applyResult.RollbackCheckpoint, exitCode, stderr)
	}

	// Verify with drush status.
	stdout, stderr, exitCode, err := cliRun(cwd, "drush", "status", "--format=json", "--root="+cwd)
	if err != nil {
		return fmt.Errorf("drush status failed: %w", err)
	}
	if exitCode != 0 {
		return fmt.Errorf("drush status failed (exit %d): %s", exitCode, stderr)
	}

	// Parse drush status output for version verification.
	var status map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &status); err == nil {
		if drupalVersion, ok := status["drupal-version"].(string); ok {
			result.VerifiedVersion = drupalVersion
		}
	}

	// Verify the resulting Drupal version matches the target.
	if result.VerifiedVersion != "" {
		verifiedMajor, err := coreupgrade.MajorVersion(result.VerifiedVersion)
		if err == nil && verifiedMajor != targetMajor {
			return fmt.Errorf("version mismatch: expected Drupal %d.x, got %s (major %d)",
				targetMajor, result.VerifiedVersion, verifiedMajor)
		}
	}

	result.Success = true

	// Remove backup on success only — keep on failure for rollback per spec.
	os.Remove(backupPath)

	data, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(data))
	return nil
}

// detectPHPVersion detects the PHP version using cliRun.
func detectPHPVersion(projectPath string) (string, error) {
	stdout, _, exitCode, err := cliRun(projectPath, "php", "-r", "echo PHP_VERSION;")
	if err != nil {
		return "", fmt.Errorf("detect PHP version: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("php command exited with code %d", exitCode)
	}
	return strings.TrimSpace(stdout), nil
}

// isPHP84OrLater checks if the PHP version is 8.4 or later.
func isPHP84OrLater(version string) bool {
	v, err := semver.Parse(version)
	if err != nil {
		return false
	}
	return semver.Satisfies(v, ">=8.4")
}

// patchSettingsPHP patches settings.php to suppress E_DEPRECATED warnings for PHP 8.4+.
func patchSettingsPHP(projectPath string) error {
	settingsPath := filepath.Join(projectPath, "web", "sites", "default", "settings.php")

	// Read current content
	content, err := os.ReadFile(settingsPath)
	if err != nil {
		return fmt.Errorf("read settings.php: %w", err)
	}

	contentStr := string(content)
	suppressionLine := "error_reporting(E_ALL & ~E_DEPRECATED & ~E_USER_DEPRECATED);"

	// Check if already patched (idempotent)
	if strings.Contains(contentStr, suppressionLine) {
		return nil
	}

	// Create backup
	backupPath := settingsPath + ".bak"
	if err := os.WriteFile(backupPath, content, 0o644); err != nil {
		return fmt.Errorf("create backup: %w", err)
	}

	// Find DDEV include block end or EOF
	ddevBlockEnd := strings.Index(contentStr, "if (file_exists(__DIR__ . '/settings.ddev.php')) {")
	insertPos := len(contentStr)

	if ddevBlockEnd != -1 {
		// Find the closing brace of the DDEV block
		blockStart := ddevBlockEnd
		braceCount := 0
		inBlock := false
		for i := blockStart; i < len(contentStr); i++ {
			if contentStr[i] == '{' {
				braceCount++
				inBlock = true
			} else if contentStr[i] == '}' {
				braceCount--
				if inBlock && braceCount == 0 {
					// Found the end of the DDEV block
					insertPos = i + 1
					break
				}
			}
		}
	}

	// Insert suppression line after DDEV block
	newContent := contentStr[:insertPos] + "\n" + suppressionLine + "\n" + contentStr[insertPos:]

	// Write updated content
	if err := os.WriteFile(settingsPath, []byte(newContent), 0o644); err != nil {
		return fmt.Errorf("write settings.php: %w", err)
	}

	return nil
}

// RunUninstall removes drup from all installed agents.
