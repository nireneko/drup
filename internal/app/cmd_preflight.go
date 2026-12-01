package app

import (
	"encoding/json"
	"fmt"
	"github.com/nireneko/drup/internal/coreupgrade"
	drupexec "github.com/nireneko/drup/internal/exec"
	"github.com/nireneko/drup/internal/gitops"
	"github.com/nireneko/drup/internal/semver"
	"os"
	"path/filepath"
	"strings"
)

const (
	CategoryEnvironment = "environment"
	CategoryReadiness   = "readiness"
)

// readinessChecks are the checks that report outstanding upgrade work rather
// than a broken environment. Failing them is the reason to run the pipeline,
// not a reason to refuse to start it.
var readinessChecks = map[string]bool{
	"core_composer_constraint": true,
	"core_module_compat":       true,
}

// drupArtifacts are paths drup itself writes into a project. They must not
// count against the working tree being clean, or taking a backup would block
// the run that requested it.
var drupArtifacts = []string{".drup/", ".drup-dump-", "drup-report.json", "drup-report.md", "rector.php", "settings.php.bak"}

// withoutDrupArtifacts filters drup's own files out of a git status listing.
func withoutDrupArtifacts(files []string) []string {
	kept := make([]string, 0, len(files))
	for _, f := range files {
		name := strings.TrimSpace(f)
		// git status --porcelain lines start with a two-character status.
		if len(name) > 3 && (name[2] == ' ' || name[1] == ' ') {
			name = strings.TrimSpace(name[2:])
		}
		name = strings.Trim(name, `"`)
		drupOwned := false
		for _, artifact := range drupArtifacts {
			if name == artifact || strings.HasPrefix(name, artifact) {
				drupOwned = true
				break
			}
		}
		if !drupOwned {
			kept = append(kept, f)
		}
	}
	return kept
}

// summarizePaths renders git status entries as a readable list, truncated so a
// large diff does not bury the rest of the report.
func summarizePaths(files []string, max int) string {
	names := make([]string, 0, len(files))
	for _, f := range files {
		name := strings.TrimSpace(f)
		if len(name) > 3 && (name[2] == ' ' || name[1] == ' ') {
			name = strings.TrimSpace(name[2:])
		}
		names = append(names, strings.Trim(name, `"`))
	}
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:max], ", ") + fmt.Sprintf(" and %d more", len(names)-max)
}

// hasComposerPackage reports whether composer.json requires a package in
// either section.
func hasComposerPackage(composerData []byte, pkg string) bool {
	var parsed struct {
		Require    map[string]string `json:"require"`
		RequireDev map[string]string `json:"require-dev"`
	}
	if err := json.Unmarshal(composerData, &parsed); err != nil {
		return false
	}
	if _, ok := parsed.Require[pkg]; ok {
		return true
	}
	_, ok := parsed.RequireDev[pkg]
	return ok
}

// restoreComposerJSON puts back the pre-upgrade file after a failed
// resolution, so the project is never left with constraints its lock cannot
// satisfy.
func restoreComposerJSON(composerPath, backupPath string) {
	data, err := os.ReadFile(backupPath)
	if err != nil {
		return
	}
	if err := os.WriteFile(composerPath, data, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "drup: warning: failed to restore %s from %s: %v\n", composerPath, backupPath, err)
	}
}

// corePlugins are the composer plugins a Drupal core upgrade needs authorized.
// Resolution succeeds without them and the install then fails, which reads as
// a mysterious late failure rather than a missing permission.
var corePlugins = []string{
	"symfony/runtime",
	"drupal/core-composer-scaffold",
	"drupal/core-project-message",
	"composer/installers",
	"cweagans/composer-patches",
}

// PreflightResult holds the outcome of each preflight check.
type PreflightResult struct {
	Check    string `json:"check"`
	Pass     bool   `json:"pass"`
	Message  string `json:"message"`
	Category string `json:"category"`
}

// categorize fills in the category and reports whether a failure blocks the run.
func categorize(results []PreflightResult) (environmentFailures, readinessFailures int) {
	for i := range results {
		r := &results[i]
		if readinessChecks[r.Check] {
			r.Category = CategoryReadiness
		} else {
			r.Category = CategoryEnvironment
		}
		if r.Pass {
			continue
		}
		if r.Category == CategoryReadiness {
			readinessFailures++
		} else {
			environmentFailures++
		}
	}
	return environmentFailures, readinessFailures
}

// RunPreflight checks project readiness for upgrade automation.
// The project path is explicit: preflight installs dev dependencies with
// composer, and inferring the target from the shell's working directory once
// left a vendor tree in an unrelated repository.
func RunPreflight(args []string) error {
	cwd := ""
	allowDirty := false
	targetMajor := 11
	for _, arg := range args {
		switch {
		case arg == "--allow-dirty":
			allowDirty = true
		case strings.HasPrefix(arg, "--target-major="):
			parsed, err := coreupgrade.MajorVersion(strings.TrimPrefix(arg, "--target-major="))
			if err != nil {
				return fmt.Errorf("invalid --target-major: %w", err)
			}
			targetMajor = parsed
		case strings.HasPrefix(arg, "-"):
			return fmt.Errorf("unknown option %q — usage: drup preflight [path] [--target-major=N] [--allow-dirty]", arg)
		default:
			cwd = arg
		}
	}
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("get working directory: %w", err)
		}
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", cwd, err)
	}
	cwd = abs
	if _, err := os.Stat(filepath.Join(cwd, "composer.json")); err != nil {
		return fmt.Errorf("not a Drupal project: no composer.json in %s", cwd)
	}

	var results []PreflightResult
	allPass := true

	// 1. Detect Drupal version from composer.lock.
	drupalVersion := detectDrupalVersion(cwd)
	if drupalVersion != "" {
		results = append(results, PreflightResult{
			Check:   "drupal_version",
			Pass:    true,
			Message: fmt.Sprintf("Drupal %s detected", drupalVersion),
		})
	} else {
		results = append(results, PreflightResult{
			Check:   "drupal_version",
			Pass:    false,
			Message: "Could not detect Drupal version from composer.lock",
		})
		allPass = false
	}

	// 2. Check git clean, ignoring drup's own artifacts. The pipeline takes a
	// backup into .drup/ before it starts, which used to make its own next
	// check fail.
	clean, files, err := gitops.IsClean(cwd)
	if err == nil {
		files = withoutDrupArtifacts(files)
		clean = len(files) == 0
	}
	if err != nil {
		results = append(results, PreflightResult{
			Check:   "git_clean",
			Pass:    false,
			Message: fmt.Sprintf("git check failed: %v", err),
		})
		allPass = false
	} else if !clean {
		// Name the files. A bare count could not be reconciled against git
		// status, which left a reader unable to tell what the check objected
		// to or whether drup had counted its own artifacts.
		//
		// A dirty tree only matters to a run that commits: it is what makes a
		// per-fix commit sweep in unrelated work. When the caller has already
		// decided not to commit — and after preflight's own composer and
		// settings.php edits, which would otherwise fail every later run — it
		// is information, not a blocker.
		results = append(results, PreflightResult{
			Check:   "git_clean",
			Pass:    allowDirty,
			Message: fmt.Sprintf("Working tree has %d uncommitted changes: %s", len(files), summarizePaths(files, 8)),
		})
		if !allowDirty {
			allPass = false
		}
	} else {
		results = append(results, PreflightResult{
			Check:   "git_clean",
			Pass:    true,
			Message: "Working tree is clean",
		})
	}

	// 3. Check composer available.
	if _, _, exitCode, err := drupexec.Run("composer", "--version"); err != nil || exitCode != 0 {
		results = append(results, PreflightResult{
			Check:   "composer",
			Pass:    false,
			Message: "composer not found on PATH",
		})
		allPass = false
	} else {
		results = append(results, PreflightResult{
			Check:   "composer",
			Pass:    true,
			Message: "composer available",
		})
	}

	// 4. Check drush available.
	drushFound := false
	for _, candidate := range []string{"drush", filepath.Join(cwd, "vendor", "bin", "drush")} {
		if _, _, exitCode, err := drupexec.Run(candidate, "--version"); err == nil && exitCode == 0 {
			drushFound = true
			break
		}
	}
	if !drushFound {
		results = append(results, PreflightResult{
			Check:   "drush",
			Pass:    false,
			Message: "drush not found on PATH or vendor/bin",
		})
		allPass = false
	} else {
		results = append(results, PreflightResult{
			Check:   "drush",
			Pass:    true,
			Message: "drush available",
		})
	}

	// 5. Install dev dependencies if missing.
	devDeps := []struct {
		Pkg string
		Dev bool
	}{
		{"drupal/upgrade_status", true},
		{"palantirnet/drupal-rector", true},
		{"mglaman/phpstan-drupal", true},
	}

	composerFile := filepath.Join(cwd, "composer.json")
	composerData, _ := os.ReadFile(composerFile)
	var composerJSON map[string]interface{}
	json.Unmarshal(composerData, &composerJSON)

	requireDev, _ := composerJSON["require-dev"].(map[string]interface{})

	for _, dep := range devDeps {
		if _, ok := requireDev[dep.Pkg]; ok {
			results = append(results, PreflightResult{
				Check:   "dev_dep_" + dep.Pkg,
				Pass:    true,
				Message: dep.Pkg + " already installed",
			})
			continue
		}

		// Install the dev dependency. It must run where the site runs: the
		// host PHP version rarely matches the container's, and composer
		// resolves platform requirements against the PHP running it.
		fmt.Printf("Installing %s...\n", dep.Pkg)
		_, stderr, exitCode, err := cliRun(cwd, "composer", "require", "--dev", dep.Pkg)
		if err != nil || exitCode != 0 {
			results = append(results, PreflightResult{
				Check:   "dev_dep_" + dep.Pkg,
				Pass:    false,
				Message: fmt.Sprintf("Failed to install %s: %s", dep.Pkg, stderr),
			})
			allPass = false
		} else {
			results = append(results, PreflightResult{
				Check:   "dev_dep_" + dep.Pkg,
				Pass:    true,
				Message: dep.Pkg + " installed",
			})
		}
	}

	// 5.5. Detect PHP version and patch settings.php for PHP 8.4+
	phpVersion, err := detectPHPVersion(cwd)
	if err != nil {
		results = append(results, PreflightResult{
			Check:   "php_version",
			Pass:    false,
			Message: fmt.Sprintf("Failed to detect PHP version: %v", err),
		})
		allPass = false
	} else {
		results = append(results, PreflightResult{
			Check:   "php_version",
			Pass:    true,
			Message: fmt.Sprintf("PHP %s detected", phpVersion),
		})

		if isPHP84OrLater(phpVersion) {
			fmt.Println("PHP 8.4+ detected, patching settings.php to suppress deprecation warnings...")
			if err := patchSettingsPHP(cwd); err != nil {
				results = append(results, PreflightResult{
					Check:   "php84_compat",
					Pass:    false,
					Message: fmt.Sprintf("Failed to patch settings.php: %v", err),
				})
				allPass = false
			} else {
				// Name the file and the backup: this is a mutation of a
				// tracked file, not just a check that passed.
				settingsPath := filepath.Join(cwd, webRootFor(cwd), "sites", "default", "settings.php")
				results = append(results, PreflightResult{
					Check:   "php84_compat",
					Pass:    true,
					Message: fmt.Sprintf("MODIFIED %s: appended error_reporting() to silence PHP 8.4 deprecation notices (original saved as settings.php.bak)", settingsPath),
				})
			}
		}
	}

	// 6. Enable upgrade_status module.
	fmt.Println("Enabling upgrade_status module...")
	// Delete conflicting update.settings config before enabling.
	_, _, _, _ = cliRun(cwd, "drush", "config:delete", "update.settings", "--root="+cwd)
	_, stderr, exitCode, err := cliRun(cwd, "drush", "en", "upgrade_status", "-y", "--root="+cwd)
	if err != nil || exitCode != 0 {
		results = append(results, PreflightResult{
			Check:   "enable_upgrade_status",
			Pass:    false,
			Message: fmt.Sprintf("Failed to enable upgrade_status: %s", stderr),
		})
		allPass = false
	} else {
		// Drush caches its command list, so upgrade_status:checkstyle stays
		// undefined until the cache is rebuilt.
		_, _, _, _ = cliRun(cwd, "drush", "cr", "--root="+cwd)
		results = append(results, PreflightResult{
			Check:   "enable_upgrade_status",
			Pass:    true,
			Message: "upgrade_status enabled",
		})
	}

	// 7. Core readiness check.
	coreResults, _ := checkCoreReadinessForMajor(cwd, targetMajor)
	for _, cr := range coreResults {
		results = append(results, cr)
		if !cr.Pass {
			allPass = false
		}
	}

	// Output results.
	environmentFailures, readinessFailures := categorize(results)
	_ = allPass

	data, _ := json.MarshalIndent(results, "", "  ")
	fmt.Println(string(data))

	if environmentFailures > 0 {
		return fmt.Errorf("preflight: %d environment check(s) failed — the pipeline cannot run until they are fixed", environmentFailures)
	}
	if readinessFailures > 0 {
		// Outstanding upgrade work is the normal state of a project about to
		// be upgraded. Gating on it would make the pipeline wait for its own
		// later stages.
		fmt.Printf("Environment ready. %d readiness item(s) remain — that is the work the pipeline performs.\n", readinessFailures)
		return nil
	}
	fmt.Println("All preflight checks passed.")
	return nil
}

// detectDrupalVersion parses composer.lock to find the drupal/core version.
func detectDrupalVersion(projectPath string) string {
	lockFile := filepath.Join(projectPath, "composer.lock")
	data, err := os.ReadFile(lockFile)
	if err != nil {
		return ""
	}

	var lock map[string]interface{}
	if err := json.Unmarshal(data, &lock); err != nil {
		return ""
	}

	packages, ok := lock["packages"].([]interface{})
	if !ok {
		return ""
	}

	for _, p := range packages {
		pkg, ok := p.(map[string]interface{})
		if !ok {
			continue
		}
		if pkg["name"] == "drupal/core" {
			if v, ok := pkg["version"].(string); ok {
				return v
			}
		}
	}
	return ""
}

// checkCoreReadiness preserves the Drupal 11 default for callers that do not
// yet carry a target major. New workflow paths must call
// checkCoreReadinessForMajor explicitly.
func checkCoreReadiness(projectPath string) ([]PreflightResult, error) {
	return checkCoreReadinessForMajor(projectPath, 11)
}

// checkCoreReadinessForMajor verifies that composer.json constraints and
// custom module/theme core_version_requirement values allow targetMajor.
func checkCoreReadinessForMajor(projectPath string, targetMajor int) ([]PreflightResult, error) {
	var results []PreflightResult
	if targetMajor < 1 {
		return nil, fmt.Errorf("target Drupal major must be positive, got %d", targetMajor)
	}

	// 1. Check composer.json drupal/core constraint.
	composerPath := filepath.Join(projectPath, "composer.json")
	composerData, err := os.ReadFile(composerPath)
	if err != nil {
		results = append(results, PreflightResult{
			Check:   "core_composer_constraint",
			Pass:    false,
			Message: "composer.json not found",
		})
		return results, nil
	}

	var composer map[string]interface{}
	if err := json.Unmarshal(composerData, &composer); err != nil {
		results = append(results, PreflightResult{
			Check:   "core_composer_constraint",
			Pass:    false,
			Message: "composer.json parse error",
		})
		return results, nil
	}

	require, _ := composer["require"].(map[string]interface{})
	coreConstraint := ""
	for _, pkg := range []string{"drupal/core", "drupal/core-recommended"} {
		if c, ok := require[pkg].(string); ok {
			coreConstraint = c
			break
		}
	}

	if coreConstraint == "" {
		results = append(results, PreflightResult{
			Check:   "core_composer_constraint",
			Pass:    false,
			Message: "drupal/core not found in composer.json require",
		})
		return results, nil
	}

	// Check whether the exact requested major is permitted.
	targetVersion, _ := semver.Parse(fmt.Sprintf("%d.0.0", targetMajor))
	if semver.Satisfies(targetVersion, coreConstraint) {
		results = append(results, PreflightResult{
			Check:   "core_composer_constraint",
			Pass:    true,
			Message: fmt.Sprintf("composer.json constraint %q allows Drupal %d", coreConstraint, targetMajor),
		})
	} else {
		results = append(results, PreflightResult{
			Check:   "core_composer_constraint",
			Pass:    false,
			Message: fmt.Sprintf("composer.json constraint %s does not permit Drupal %d", coreConstraint, targetMajor),
		})
	}

	// 2. Scan custom modules/themes for core_version_requirement.
	drupalRoot := resolveDrupalRoot(projectPath)
	customModulesDir := filepath.Join(drupalRoot, "modules", "custom")
	customThemesDir := filepath.Join(drupalRoot, "themes", "custom")

	infoFiles := findInfoYMLFiles(customModulesDir)
	infoFiles = append(infoFiles, findInfoYMLFiles(customThemesDir)...)

	if len(infoFiles) == 0 {
		results = append(results, PreflightResult{
			Check:   "core_module_compat",
			Pass:    true,
			Message: "no custom code to check",
		})
		return results, nil
	}

	var blockers []string
	for _, infoFile := range infoFiles {
		data, err := os.ReadFile(infoFile)
		if err != nil {
			continue
		}
		constraint := parseCoreVersionRequirementFromInfo(string(data))
		if constraint == "" {
			continue
		}
		if !semver.Satisfies(targetVersion, constraint) {
			// Extract module/theme name from path.
			name := filepath.Base(filepath.Dir(infoFile))
			blockers = append(blockers, fmt.Sprintf("%s (constraint: %s)", name, constraint))
		}
	}

	if len(blockers) > 0 {
		results = append(results, PreflightResult{
			Check:   "core_module_compat",
			Pass:    false,
			Message: fmt.Sprintf("blockers: %s", strings.Join(blockers, ", ")),
		})
	} else {
		results = append(results, PreflightResult{
			Check:   "core_module_compat",
			Pass:    true,
			Message: fmt.Sprintf("all %d custom modules/themes allow Drupal %d", len(infoFiles), targetMajor),
		})
	}

	return results, nil
}

// findInfoYMLFiles finds all .info.yml files in subdirectories of dir.
func findInfoYMLFiles(dir string) []string {
	var files []string
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if e.IsDir() {
			infoPath := filepath.Join(dir, e.Name(), e.Name()+".info.yml")
			if _, err := os.Stat(infoPath); err == nil {
				files = append(files, infoPath)
			}
		}
	}
	return files
}

// parseCoreVersionRequirementFromInfo extracts core_version_requirement from .info.yml content.
func parseCoreVersionRequirementFromInfo(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "core_version_requirement:") {
			val := strings.TrimPrefix(line, "core_version_requirement:")
			val = strings.TrimSpace(val)
			val = strings.Trim(val, `"'`)
			return val
		}
	}
	return ""
}

// UpgradeCoreResult is the JSON output of RunUpgradeCore.
