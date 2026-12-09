package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/nireneko/drup/internal/audit"
	"github.com/nireneko/drup/internal/envdetect"
	"github.com/nireneko/drup/internal/inventory"
	"github.com/nireneko/drup/internal/mcp"
	"github.com/nireneko/drup/internal/operation"
	"github.com/nireneko/drup/internal/runstate"
	"github.com/nireneko/drup/internal/session"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var defaultEnvDetector envdetect.Detector = envdetect.NewDetector()

// defaultExecTimeout bounds subprocess invocations whose descriptor has no
// explicit timeout. Without a deadline a hanging
// drush/composer call blocks its MCP request forever — the stdio server
// handles requests synchronously, so one stuck call stalls every
// subsequent tool call too.
var defaultExecTimeout = 5 * time.Minute

// resolveExecTimeout returns the timeout carried by the canonical ToolSpec.
// Keeping it in the descriptor prevents the retry/execution boundary from
// silently drifting away from the MCP catalog.
func toolSpecTimeout(toolName string) time.Duration {
	if spec, ok := mcp.ToolSpecByName(toolName); ok && spec.Timeout > 0 {
		return spec.Timeout
	}
	return defaultExecTimeout
}

// resolveExecTimeout is a test seam over the descriptor lookup. Production
// code always uses toolSpecTimeout; tests can shorten one handler deadline
// without mutating the global catalog.
var resolveExecTimeout = toolSpecTimeout

// drushBlocklist contains the canonical drush command names that must not be
// executed via drush_exec. Evaluated after normalizeDrushCommand resolves
// aliases, so an alias of a blocked command is blocked identically to its
// canonical form.
var drushBlocklist = map[string]bool{
	"sql-drop":         true,
	"site-install":     true,
	"site:install":     true,
	"sql-sanitize":     true,
	"php-eval":         true,
	"php:script":       true,
	"core:execute-cli": true,
	"sql:query":        true,
}

// drushAliasMap resolves known drush command aliases to their canonical
// form, evaluated before drushBlocklist so an alias cannot bypass it.
var drushAliasMap = map[string]string{
	"sqlq":         "sql:query",
	"sql-cli":      "sql:query",
	"sqlc":         "sql:query",
	"scr":          "php:script",
	"ev":           "php-eval",
	"exec":         "core:execute-cli",
	"core:execute": "core:execute-cli",
}

// normalizeDrushCommand trims whitespace, lowercases, and resolves known
// aliases to their canonical drush command name so blocklist evaluation
// cannot be bypassed via an alias, case, or surrounding whitespace.
func normalizeDrushCommand(cmd string) string {
	normalized := strings.ToLower(strings.TrimSpace(cmd))
	if canonical, ok := drushAliasMap[normalized]; ok {
		return canonical
	}
	return normalized
}

// shellMetacharPattern matches shell injection characters, including
// newlines, so a command or argument cannot smuggle a second statement.
var shellMetacharPattern = regexp.MustCompile("[;|&$`\n]")

// composerPackagePattern validates composer package names.
var composerPackagePattern = regexp.MustCompile(`^[a-z0-9]([_.\-]?[a-z0-9]+)*/[a-z0-9]([_.\-]?[a-z0-9]+)*(:[a-zA-Z0-9^~<>=*. -]+)?$`)

// moduleNamePattern validates Drupal module machine names.
var moduleNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// WireMCPTools registers real handlers from the MCP descriptor catalog. The
// descriptor, rather than a second hand-maintained registration list, decides
// which tools cross the mutating guard boundary.
func WireMCPTools(s *mcp.Server) {
	handlers := map[string]mcp.ToolHandler{
		"scan":                    realHandleScan,
		"prepare_upgrade_status":  realHandlePrepareUpgradeStatus,
		"autofix":                 realHandleAutofix,
		"contrib_check":           realHandleContribCheck,
		"issue_patches":           realHandleIssuePatches,
		"apply_patch":             realHandleApplyPatch,
		"validate":                realHandleValidate,
		"create_patch":            realHandleCreatePatch,
		"detect_env":              realHandleDetectEnv,
		"composer_require":        realHandleComposerRequire,
		"drush_exec":              realHandleDrushExec,
		"contrib_upgrade_path":    realHandleContribUpgradePath,
		"contrib_plan":            realHandleContribPlan,
		"upgrade_scan":            realHandleUpgradeScan,
		"patch_status":            realHandlePatchStatus,
		"patch_rollback":          realHandlePatchRollback,
		"inventory_capture":       realHandleInventoryCapture,
		"generate_report":         realHandleGenerateReport,
		"module_info":             realHandleModuleInfo,
		"drupal_version_matrix":   realHandleDrupalVersionMatrix,
		"core_upgrade_check":      realHandleCoreUpgradeCheck,
		"core_upgrade_apply":      realHandleCoreUpgradeApply,
		"patch_reconcile":         realHandlePatchReconcile,
		"cleanup":                 realHandleCleanup,
		"custom_compat_fix":       realHandleCustomCompatFix,
		"contrib_allow_lenient":   realHandleContribAllowLenient,
		"contrib_compat_patch":    realHandleContribCompatPatch,
		"restore_check":           realHandleRestoreCheck,
		"restore_recover":         realHandleRestoreRecover,
		"test_backup_create":      realHandleTestBackupCreate,
		"test_backup_list":        realHandleTestBackupList,
		"test_backup_restore":     realHandleTestBackupRestore,
		"test_backup_delete":      realHandleTestBackupDelete,
		"module_release_info":     realHandleModuleReleaseInfo,
		"contrib_upgrade_history": realHandleContribUpgradeHistory,
		"contrib_report_upgrade":  realHandleContribReportUpgrade,
		"session_open":            realHandleSessionOpen,
		"pipeline_status":         realHandlePipelineStatus,
		"operation_reconcile":     realHandleOperationReconcile,
		"checkpoint_commit":       realHandleCheckpointCommit,
		"checkpoint_execute":      realHandleCheckpointExecute,
		"run_create":              realHandleRunCreate,
		"run_status":              realHandleRunStatus,
		"run_record":              realHandleRunRecord,
		"run_confirm":             realHandleRunConfirm,
		"run_block":               realHandleRunBlock,
		"run_abandon":             realHandleRunAbandon,
	}
	for _, spec := range mcp.ToolSpecs() {
		handler, ok := handlers[spec.Name]
		if !ok {
			panic("missing real handler for tool descriptor: " + spec.Name)
		}
		if spec.Effect == mcp.EffectMutating && !spec.ReconcilesOperation {
			handler = guardHandler(spec, handler)
		}
		s.RegisterTool(spec.Name, handler)
	}
}

// realHandleOperationReconcile resolves an unknown operation from observable
// filesystem evidence. It accepts no client "success" boolean: the artifact
// must exist below the canonical project root before it can be recorded.
func realHandleOperationReconcile(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath  string `json:"project_path"`
		RunID        string `json:"run_id"`
		RequestID    string `json:"request_id"`
		EvidencePath string `json:"evidence_path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" || params.RunID == "" || params.RequestID == "" || params.EvidencePath == "" {
		return nil, fmt.Errorf("project_path, run_id, request_id, and evidence_path are required")
	}
	root, err := session.CanonicalRoot(params.ProjectPath)
	if err != nil {
		return nil, fmt.Errorf("resolve project path: %w", err)
	}
	if _, err := runstate.NewStore(root).ValidateMutation(params.RunID, root, "operation_reconcile"); err != nil {
		return nil, err
	}
	evidence := filepath.Clean(params.EvidencePath)
	if filepath.IsAbs(evidence) || evidence == ".." || strings.HasPrefix(evidence, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("evidence_path must stay inside project_path")
	}
	fullPath := filepath.Join(root, evidence)
	info, err := os.Stat(fullPath)
	if err != nil || info.IsDir() {
		if err != nil {
			return nil, fmt.Errorf("observable evidence unavailable: %w", err)
		}
		return nil, fmt.Errorf("observable evidence must be a file")
	}

	store := operation.NewStore(root)
	op, err := store.Reconcile(params.RequestID, operation.Evidence{Kind: "filesystem_file", Value: evidence}, json.RawMessage(fmt.Sprintf(`{"success":true,"reconciled":true,"evidence_path":%q}`, evidence)))
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]interface{}{
		"success":         true,
		"request_id":      op.RequestID,
		"operation_state": op.State,
		"evidence":        op.Evidence,
	})
}

// realHandlePipelineStatus summarizes the project's mutation ledger
// (specs/mutation-audit's pipeline_status Tool requirement): per-tool
// counts, total mutations, and the remaining mutation-cap headroom for
// whichever window currently applies (per-session if a matching session is
// bound, otherwise per-day). A project with no ledger yet returns zero
// counts and the full cap, never an error.
func realHandlePipelineStatus(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}

	records, err := audit.ReadAll(params.ProjectPath)
	if err != nil {
		return nil, err
	}

	perTool := map[string]int{}
	for _, r := range records {
		perTool[r.Tool]++
	}

	hasSession := false
	var openedAt time.Time
	if sess, ok := session.Current(); ok {
		if root, rerr := session.ResolveSymlinks(params.ProjectPath); rerr == nil && root == sess.Root {
			hasSession = true
			openedAt = sess.OpenedAt
		}
	}
	_, count, capN, capErr := audit.CheckCap(params.ProjectPath, hasSession, openedAt)
	remaining := capN - count
	if capErr != nil || remaining < 0 {
		remaining = 0
	}

	result := map[string]interface{}{
		"per_tool_counts": perTool,
		"total_mutations": len(records),
		"remaining_cap":   remaining,
	}
	return json.Marshal(result)
}

func realHandleDetectEnv(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
		ForceDetect bool   `json:"force_detect"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}

	detection, err := defaultEnvDetector.Detect(params.ProjectPath, params.ForceDetect)
	if err != nil {
		return nil, err
	}

	result := map[string]interface{}{
		"environment":    string(detection.Environment),
		"command_prefix": detection.CommandPrefix,
		"detected_at":    detection.DetectedAt.Format(time.RFC3339),
	}
	return json.Marshal(result)
}

func realHandleInventoryCapture(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath string `json:"project_path"`
		RunID       string `json:"run_id"`
		Stage       string `json:"stage"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.RunID == "" {
		return nil, fmt.Errorf("run_id is required")
	}
	store, root, err := canonicalRunStore(params.ProjectPath)
	if err != nil {
		return nil, err
	}
	snapshot, err := inventory.Capture(root)
	if err != nil {
		return nil, err
	}
	var run runstate.Run
	switch params.Stage {
	case "baseline":
		run, err = store.RecordInventoryBaseline(params.RunID, snapshot)
	case "final":
		run, err = store.RecordInventoryFinal(params.RunID, snapshot)
	default:
		return nil, fmt.Errorf("stage must be baseline or final")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]interface{}{"success": true, "run": run, "inventory": snapshot})
}

func realHandleCleanup(args json.RawMessage) (json.RawMessage, error) {
	var params struct {
		ProjectPath    string `json:"project_path"`
		ValidatePassed bool   `json:"validate_passed"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, err
	}
	if params.ProjectPath == "" {
		return nil, fmt.Errorf("project_path is required")
	}

	cliArgs := []string{params.ProjectPath}
	if params.ValidatePassed {
		cliArgs = append(cliArgs, "--validate-passed")
	} else {
		cliArgs = append(cliArgs, "--validate-failed")
	}

	// Capture RunCleanup's output directly into an in-memory buffer instead
	// of swapping the process-global os.Stdout through an os.Pipe. A pipe
	// has a fixed kernel buffer and needs a concurrent reader draining it;
	// a bytes.Buffer just grows, so there is no deadlock risk regardless of
	// output size, and no global state is mutated for the call's duration.
	var buf bytes.Buffer
	err := RunCleanup(&buf, cliArgs)
	if err != nil {
		return nil, err
	}

	// Parse the JSON output from RunCleanup and return it.
	var result interface{}
	if jsonErr := json.Unmarshal(buf.Bytes(), &result); jsonErr == nil {
		return json.Marshal(result)
	}
	// If not valid JSON, wrap the output.
	return json.Marshal(map[string]interface{}{
		"success": true,
		"output":  buf.String(),
	})
}
