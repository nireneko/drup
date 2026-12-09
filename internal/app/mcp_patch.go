package app

import (
	"encoding/json"
	"fmt"
	"github.com/nireneko/drup/internal/composerutil"
	drupexec "github.com/nireneko/drup/internal/exec"
	"github.com/nireneko/drup/internal/patch"
	"github.com/nireneko/drup/internal/patchreconcile"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func realHandleApplyPatch(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		PatchURL        string `json:"patch_url"`
		ProjectPath     string `json:"project_path"`
		ComposerPackage string `json:"composer_package,omitempty"`
		Description     string `json:"description,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}

	result, err := DoApplyPatch(params.PatchURL, params.ProjectPath, params.ComposerPackage, params.Description)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// normalizePatchPaths rewrites the absolute paths git --no-index emits into
// module-relative ones, so the patch applies from the package root with -p1
// like every other composer patch.
func normalizePatchPaths(diff, pristineDir, moduleDir string) string {
	sep := string(os.PathSeparator)
	for _, dir := range []string{pristineDir, moduleDir} {
		// git writes "a/" + path-without-leading-slash, so collapsing the
		// directory to a bare separator keeps the a/ and b/ prefixes intact.
		diff = strings.ReplaceAll(diff, dir+sep, sep)
		diff = strings.ReplaceAll(diff, strings.TrimPrefix(dir, sep)+sep, "")
	}
	return diff
}

// copyTree copies a directory recursively, following the same rules as the
// backup helper: regular files and directories only.
func copyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
}

func realHandleCreatePatch(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ModuleName         string `json:"module_name"`
		DeprecationDetails string `json:"deprecation_details"`
		ProjectPath        string `json:"project_path,omitempty"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}

	// Resolve project path: use provided project_path or fall back to cwd.
	projectPath := params.ProjectPath
	if projectPath == "" {
		var err error
		projectPath, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}

	// Determine web root from composer.json scaffold config.
	webRoot := composerutil.ReadWebRoot(projectPath)

	modulePath := filepath.Join(projectPath, webRoot, "modules", "contrib", params.ModuleName)
	if _, err := os.Stat(modulePath); os.IsNotExist(err) {
		return nil, fmt.Errorf("module %s not found at %s", params.ModuleName, modulePath)
	}

	// Snapshot the module before rector touches it. Contrib lives under
	// web/modules/contrib, which every composer-based Drupal project
	// gitignores, so "git diff" against the repository sees nothing at all.
	pristine, err := os.MkdirTemp("", "drup-pristine-*")
	if err != nil {
		return nil, fmt.Errorf("create pristine copy: %w", err)
	}
	defer os.RemoveAll(pristine)
	pristineModule := filepath.Join(pristine, params.ModuleName)
	if err := copyTree(modulePath, pristineModule); err != nil {
		return nil, fmt.Errorf("copy module for diff: %w", err)
	}

	// Run rector on the specific module, through the environment prefix so it
	// uses the site's PHP version.
	configPath, err := ensureRectorConfig(projectPath)
	if err != nil {
		return nil, err
	}
	rectorTarget := modulePath
	if rel, relErr := filepath.Rel(projectPath, modulePath); relErr == nil && isContainerized(projectPath) {
		rectorTarget = rel
	}
	_, _, _, err = cliRun(projectPath, projectRelPath(projectPath, "vendor", "bin", "rector"), "process", rectorTarget, "--config="+configPath)
	if err != nil {
		return nil, fmt.Errorf("rector process: %w", err)
	}

	// Generate diff between the snapshot and the rewritten module.
	// --no-index compares two trees regardless of .gitignore, and exits 1 when
	// they differ.
	stdout, _, exitCode, err := drupexec.Run("git", "diff", "--no-index", "--no-color", pristineModule, modulePath)
	if err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	stdout = normalizePatchPaths(stdout, pristineModule, modulePath)
	// --no-index reports differences with exit code 1; only higher codes are
	// real failures.
	if exitCode == 1 && stdout != "" {
		exitCode = 0
	}
	if exitCode != 0 || stdout == "" {
		response := map[string]interface{}{
			"patch_path": "",
			"applied":    false,
		}
		return json.Marshal(response)
	}

	// Write patch to temp file.
	// composer.json references patches by path, so they must live inside the
	// project. A file under /tmp disappears and breaks every later
	// composer install.
	patchDir := filepath.Join(projectPath, "patches", params.ModuleName)
	if err := os.MkdirAll(patchDir, 0o755); err != nil {
		return nil, fmt.Errorf("create patch directory: %w", err)
	}
	patchFile, err := os.CreateTemp(patchDir, fmt.Sprintf("drup-%s-*.patch", params.ModuleName))
	// CreateTemp uses 0600; composer and CI need to read the patch too.
	if err != nil {
		return nil, err
	}
	if _, err := patchFile.WriteString(stdout); err != nil {
		patchFile.Close()
		os.Remove(patchFile.Name())
		return nil, err
	}
	patchFile.Close()
	if err := os.Chmod(patchFile.Name(), 0o644); err != nil {
		return nil, fmt.Errorf("set patch permissions: %w", err)
	}

	response := map[string]interface{}{
		"patch_path": patchFile.Name(),
		"applied":    true,
	}
	return json.Marshal(response)
}

// --- New tool handlers ---

func realHandlePatchStatus(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath     string `json:"project_path"`
		PatchURL        string `json:"patch_url"`
		ComposerPackage string `json:"composer_package"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}
	if params.PatchURL == "" && params.ComposerPackage == "" {
		return nil, fmt.Errorf("patch_url or composer_package is required")
	}

	// Read composer.json.
	composerPath := filepath.Join(params.ProjectPath, "composer.json")
	composerData, err := os.ReadFile(composerPath)
	if err != nil {
		return nil, fmt.Errorf("read composer.json: %w", err)
	}

	var composerJSON struct {
		Extra struct {
			Patches map[string]patchList `json:"patches"`
		} `json:"extra"`
	}
	if err := json.Unmarshal(composerData, &composerJSON); err != nil {
		return nil, fmt.Errorf("parse composer.json: %w", err)
	}

	type patchInfoResult struct {
		URL         string `json:"url"`
		Package     string `json:"package"`
		Description string `json:"description"`
	}

	registeredInComposer := false
	var foundPatchInfo *patchInfoResult

	// Search patches.
	for pkg, entries := range composerJSON.Extra.Patches {
		if params.ComposerPackage != "" && pkg != params.ComposerPackage {
			continue
		}
		for _, entry := range entries {
			match := false
			if params.PatchURL != "" {
				match = entry.URL == params.PatchURL || strings.Contains(entry.URL, params.PatchURL) || strings.Contains(params.PatchURL, entry.URL)
			} else {
				match = true // Just matching by package.
			}
			if match {
				registeredInComposer = true
				foundPatchInfo = &patchInfoResult{
					URL:         entry.URL,
					Package:     pkg,
					Description: entry.Description,
				}
				break
			}
		}
		if foundPatchInfo != nil {
			break
		}
	}

	// Check git log for the patch commit. drup commits patches as
	// "apply D11 patch to <package>", so searching for the URL never matched
	// its own commits.
	commitHash := ""
	pkg := params.ComposerPackage
	if pkg == "" && foundPatchInfo != nil {
		pkg = foundPatchInfo.Package
	}
	searchTerms := []string{}
	if pkg != "" {
		searchTerms = append(searchTerms, patch.CommitSubject(pkg))
	}
	if params.PatchURL != "" {
		searchTerms = append(searchTerms, params.PatchURL)
	}
	if foundPatchInfo != nil && foundPatchInfo.URL != "" {
		searchTerms = append(searchTerms, foundPatchInfo.URL)
	}
	for _, searchTerm := range searchTerms {
		stdout, _, gitExit, _ := drupexec.Run("git", "-C", params.ProjectPath, "log", "--oneline", "--fixed-strings", "--grep="+searchTerm)
		if gitExit != 0 || strings.TrimSpace(stdout) == "" {
			continue
		}
		parts := strings.Fields(strings.Split(strings.TrimSpace(stdout), "\n")[0])
		if len(parts) > 0 {
			commitHash = parts[0]
			break
		}
	}

	// Determine is_applied.
	isApplied := registeredInComposer // If registered, assume applied.
	if registeredInComposer && commitHash != "" {
		// Check if there's a revert commit.
		revertStdout, _, revertExit, _ := drupexec.Run("git", "-C", params.ProjectPath, "log", "--oneline", "--grep=Revert")
		if revertExit == 0 && strings.Contains(revertStdout, commitHash) {
			isApplied = false
		}
	}

	result := map[string]interface{}{
		"is_applied":             isApplied,
		"commit_hash":            commitHash,
		"registered_in_composer": registeredInComposer,
		"patch_info":             foundPatchInfo,
	}
	return json.Marshal(result)
}

type patchEntry struct {
	URL         string `json:"url"`
	Description string `json:"description"`
}

// patchList reads the composer-patches entries for one package. The supported
// format maps a description to a patch URL; drup used to write a list of
// objects instead, so both shapes are accepted on read.
type patchList []patchEntry

func (p *patchList) UnmarshalJSON(data []byte) error {
	var asMap map[string]string
	if err := json.Unmarshal(data, &asMap); err == nil {
		descriptions := make([]string, 0, len(asMap))
		for description := range asMap {
			descriptions = append(descriptions, description)
		}
		sort.Strings(descriptions)
		list := make(patchList, 0, len(asMap))
		for _, description := range descriptions {
			list = append(list, patchEntry{URL: asMap[description], Description: description})
		}
		*p = list
		return nil
	}

	var asList []patchEntry
	if err := json.Unmarshal(data, &asList); err != nil {
		return fmt.Errorf("unsupported extra.patches entry: %w", err)
	}
	*p = asList
	return nil
}

// MarshalJSON always writes the format composer-patches understands.
func (p patchList) MarshalJSON() ([]byte, error) {
	out := make(map[string]string, len(p))
	for _, entry := range p {
		key := entry.Description
		if key == "" {
			key = entry.URL
		}
		out[key] = entry.URL
	}
	return json.Marshal(out)
}

func realHandlePatchRollback(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath     string `json:"project_path"`
		PatchURL        string `json:"patch_url"`
		ComposerPackage string `json:"composer_package"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" || params.PatchURL == "" || params.ComposerPackage == "" {
		return nil, fmt.Errorf("project_path, patch_url, and composer_package are required")
	}

	// Verify it's a git repo.
	_, _, gitExit, _ := drupexec.Run("git", "-C", params.ProjectPath, "rev-parse", "--git-dir")
	if gitExit != 0 {
		result := map[string]interface{}{
			"success":               false,
			"reverted_commit":       "",
			"removed_from_composer": false,
			"error":                 "not a git repository",
		}
		return json.Marshal(result)
	}

	// Check working tree clean.
	statusStdout, _, _, _ := drupexec.Run("git", "-C", params.ProjectPath, "status", "--porcelain")
	if strings.TrimSpace(statusStdout) != "" {
		result := map[string]interface{}{
			"success":               false,
			"reverted_commit":       "",
			"removed_from_composer": false,
			"error":                 "working tree is dirty; commit or stash changes first",
		}
		return json.Marshal(result)
	}

	// Get patch status to find commit hash.
	statusArgs := json.RawMessage(fmt.Sprintf(`{"project_path":%q,"patch_url":%q,"composer_package":%q}`,
		params.ProjectPath, params.PatchURL, params.ComposerPackage))
	statusResult, err := realHandlePatchStatus(statusArgs)
	if err != nil {
		return nil, err
	}

	var status struct {
		IsApplied  bool   `json:"is_applied"`
		CommitHash string `json:"commit_hash"`
		PatchInfo  *struct {
			URL     string `json:"url"`
			Package string `json:"package"`
		} `json:"patch_info"`
	}
	if err := json.Unmarshal(statusResult, &status); err != nil {
		return nil, err
	}

	if !status.IsApplied {
		result := map[string]interface{}{
			"success":               false,
			"reverted_commit":       "",
			"removed_from_composer": false,
			"error":                 "patch is not applied",
		}
		return json.Marshal(result)
	}

	if status.CommitHash == "" {
		result := map[string]interface{}{
			"success":               false,
			"reverted_commit":       "",
			"removed_from_composer": false,
			"error":                 "cannot find patch commit to revert",
		}
		return json.Marshal(result)
	}

	// Keep a copy of the patch: reverting the commit removes the file, and the
	// patched code itself lives in a gitignored directory that the revert
	// cannot touch.
	patchCopy := ""
	if info := status.PatchInfo; info != nil && info.URL != "" {
		if local, isLocal, localErr := patch.LocalPatchPath(info.URL, params.ProjectPath); localErr == nil && isLocal {
			if data, readErr := os.ReadFile(local); readErr == nil {
				if tmp, tmpErr := os.CreateTemp("", "drup-rollback-*.patch"); tmpErr == nil {
					if _, writeErr := tmp.Write(data); writeErr == nil {
						patchCopy = tmp.Name()
						defer os.Remove(patchCopy)
					}
					tmp.Close()
				}
			}
		}
	}

	// Step 1: git revert (atomic — must succeed before modifying composer.json).
	revertStdout, revertStderr, revertExit, revertErr := drupexec.Run("git", "-C", params.ProjectPath, "revert", status.CommitHash, "--no-edit")
	if revertErr != nil {
		return nil, fmt.Errorf("git revert: %w", revertErr)
	}
	if revertExit != 0 {
		result := map[string]interface{}{
			"success":               false,
			"reverted_commit":       "",
			"removed_from_composer": false,
			"error":                 fmt.Sprintf("revert conflict: %s", revertStderr),
		}
		return json.Marshal(result)
	}

	// Reverse the patch in the package directory when the code is not tracked.
	if patchCopy != "" {
		pkgName := params.ComposerPackage
		if pkgName == "" && status.PatchInfo != nil {
			pkgName = status.PatchInfo.Package
		}
		patch.ReverseInPackage(params.ProjectPath, pkgName, patchCopy)
	}

	// Get new revert commit hash.
	revertedCommit := ""
	if revertStdout != "" {
		parts := strings.Fields(strings.TrimSpace(revertStdout))
		if len(parts) >= 2 {
			revertedCommit = strings.TrimPrefix(parts[1], "]")
			// Try to get the actual hash from git log.
			logStdout, _, _, _ := drupexec.Run("git", "-C", params.ProjectPath, "log", "--oneline", "-1")
			if logStdout != "" {
				logParts := strings.Fields(strings.TrimSpace(logStdout))
				if len(logParts) > 0 {
					revertedCommit = logParts[0]
				}
			}
		}
	}

	// Step 2: Remove from composer.json.
	composerPath := filepath.Join(params.ProjectPath, "composer.json")
	composerData, err := os.ReadFile(composerPath)
	if err != nil {
		result := map[string]interface{}{
			"success":               true,
			"reverted_commit":       revertedCommit,
			"removed_from_composer": false,
			"error":                 "warning: could not read composer.json",
		}
		return json.Marshal(result)
	}

	var composerMap map[string]json.RawMessage
	if err := json.Unmarshal(composerData, &composerMap); err != nil {
		result := map[string]interface{}{
			"success":               true,
			"reverted_commit":       revertedCommit,
			"removed_from_composer": false,
			"error":                 "warning: could not parse composer.json",
		}
		return json.Marshal(result)
	}

	// Remove patch entry from extra.patches.
	var extra map[string]json.RawMessage
	if raw, ok := composerMap["extra"]; ok {
		json.Unmarshal(raw, &extra)
	}
	if extra != nil {
		var patches map[string]json.RawMessage
		if raw, ok := extra["patches"]; ok {
			json.Unmarshal(raw, &patches)
		}
		if patches != nil {
			if raw, ok := patches[params.ComposerPackage]; ok {
				var entries patchList
				json.Unmarshal(raw, &entries)
				// Filter out the matching patch.
				var remaining patchList
				for _, e := range entries {
					if e.URL != params.PatchURL {
						remaining = append(remaining, e)
					}
				}
				if len(remaining) == 0 {
					delete(patches, params.ComposerPackage)
				} else {
					newEntries, _ := json.Marshal(remaining)
					patches[params.ComposerPackage] = newEntries
				}
			}
			newPatches, _ := json.Marshal(patches)
			extra["patches"] = newPatches
		}
		newExtra, _ := json.Marshal(extra)
		composerMap["extra"] = newExtra
	}

	updatedComposer, err := json.MarshalIndent(composerMap, "", "    ")
	if err != nil {
		return nil, fmt.Errorf("encode updated composer.json: %w", err)
	}
	if err := os.WriteFile(composerPath, updatedComposer, 0o644); err != nil {
		return nil, fmt.Errorf("write updated composer.json: %w", err)
	}

	// Step 3: composer update for the package.
	detection, _ := defaultEnvDetector.Detect(params.ProjectPath, false)
	_, compStderr, compExit, _ := drupexec.RunWithEnv(params.ProjectPath, detection.CommandPrefix, "composer", "update", params.ComposerPackage)

	result := map[string]interface{}{
		"success":               true,
		"reverted_commit":       revertedCommit,
		"removed_from_composer": true,
	}
	if compExit != 0 {
		result["error"] = fmt.Sprintf("warning: composer update failed: %s", compStderr)
	}
	return json.Marshal(result)
}

func realHandlePatchReconcile(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		Module          string `json:"module_machine_name"`
		CurrentPatchURL string `json:"current_patch_url"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if !moduleNamePattern.MatchString(params.Module) {
		return nil, fmt.Errorf("invalid module machine name: %s", params.Module)
	}
	if params.CurrentPatchURL == "" {
		return nil, fmt.Errorf("current_patch_url is required")
	}

	result, err := patchreconcile.Reconcile(params.Module, params.CurrentPatchURL)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}
