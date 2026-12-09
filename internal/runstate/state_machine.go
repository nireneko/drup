package runstate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func validateCreate(input CreateInput) error {
	if strings.TrimSpace(input.ID) == "" || strings.Contains(input.ID, "/") || strings.Contains(input.ID, "..") {
		return fmt.Errorf("run_id must be a safe non-empty identifier")
	}
	if input.TargetMajor < 1 {
		return fmt.Errorf("target_major must be positive")
	}
	strategy := normalizedCommitStrategy(input.CommitStrategy)
	if strategy != CommitStrategyNone && strategy != CommitStrategySingle && strategy != CommitStrategyPerFix {
		return fmt.Errorf("commit_strategy must be none, single, or per-fix")
	}
	return nil
}

func normalizedCommitStrategy(strategy CommitStrategy) CommitStrategy {
	if strategy == "" {
		return CommitStrategyNone
	}
	return strategy
}

func evidenceFromInput(phase Phase, action Action, input RecordInput) Evidence {
	return Evidence{
		Phase: phase, Action: action, Kind: input.Kind, Summary: sanitizeSummary(input.Summary),
		PayloadHash: hashPayload(input.Payload), ValidationHash: input.ValidationHash,
		CandidateHash: input.CandidateHash, Paths: append([]string(nil), input.Paths...),
		Target: input.Target, RecordedAt: time.Now().UTC(),
	}
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func actionsFor(run Run) []Action {
	if run.Status == StatusBlocked {
		return []Action{ActionResolveBlock}
	}
	if run.Status != StatusActive {
		return nil
	}
	if action, ok := phaseRecordAction[run.Phase]; ok {
		return []Action{action}
	}
	return nil
}

var phaseRecordAction = map[Phase]Action{
	PhaseGitSafety: ActionRecordGitSafety, PhaseEnvironment: ActionRecordEnvironment,
	PhaseTooling: ActionRecordTooling, PhaseInitialBackup: ActionRecordInitialBackup,
	PhaseBaseline: ActionRecordBaseline, PhaseCustomTheme: ActionRecordCustomTheme,
	PhaseContribPatch: ActionRecordContribPatch, PhaseContribMinor: ActionRecordContribMinor,
	PhaseContribMajor: ActionRecordContribMajor, PhaseCoreLoop: ActionRecordCoreLoop,
	PhaseCleanup: ActionRecordCleanup, PhaseReport: ActionRecordReport,
}

var actionNextPhase = map[Action]Phase{
	ActionRecordGitSafety: PhaseEnvironment, ActionRecordEnvironment: PhaseTooling,
	ActionRecordTooling: PhaseInitialBackup, ActionRecordInitialBackup: PhaseBaseline,
	ActionRecordBaseline: PhaseCustomTheme, ActionRecordCustomTheme: PhaseContribPatch,
	ActionRecordContribPatch: PhaseContribMinor, ActionRecordContribMinor: PhaseContribMajor,
	ActionRecordContribMajor: PhaseCoreLoop, ActionRecordCoreLoop: PhaseCleanup,
	ActionRecordCleanup: PhaseReport, ActionRecordReport: PhaseCompleted,
}

func nextPhase(action Action) (Phase, bool) { phase, ok := actionNextPhase[action]; return phase, ok }
func containsAction(actions []Action, wanted Action) bool {
	for _, action := range actions {
		if action == wanted {
			return true
		}
	}
	return false
}
func appendUniqueAction(actions []Action, wanted Action) []Action {
	if containsAction(actions, wanted) {
		return actions
	}
	return append(actions, wanted)
}

func toolAllowed(run Run, tool string) bool {
	if tool == "operation_reconcile" {
		return true
	}
	if tool == "test_backup_create" {
		return run.Phase == PhaseInitialBackup
	}
	if tool == "core_upgrade_apply_dry_run" {
		return run.Phase == PhaseCoreLoop
	}
	if tool == "core_upgrade_apply" {
		return run.Phase == PhaseCoreLoop && containsAction(run.Confirmations, ActionConfirmCoreUpgrade)
	}
	if tool == "test_backup_restore" || tool == "restore_recover" {
		return containsAction(run.Confirmations, ActionConfirmRestore)
	}
	switch tool {
	case "checkpoint_execute", "checkpoint_commit":
		return checkpointPhase(run.Phase)
	case "test_backup_delete":
		return run.Phase == PhaseInitialBackup || run.Phase == PhaseCleanup || run.Phase == PhaseReport
	case "prepare_upgrade_status":
		return run.Phase == PhaseTooling
	case "autofix", "create_patch", "custom_compat_fix":
		return run.Phase == PhaseCustomTheme
	case "apply_patch", "patch_rollback", "contrib_compat_patch":
		return run.Phase == PhaseContribPatch
	case "generate_report":
		return run.Phase == PhaseReport
	case "composer_require", "drush_exec":
		return run.Phase == PhaseTooling || run.Phase == PhaseContribMinor || run.Phase == PhaseContribMajor || run.Phase == PhaseCoreLoop || run.Phase == PhaseCleanup
	case "contrib_allow_lenient":
		return run.Phase == PhaseContribMinor || run.Phase == PhaseContribMajor
	case "cleanup":
		return run.Phase == PhaseCleanup
	default:
		return false
	}
}

func hashPayload(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value interface{}
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

func sanitizeSummary(summary string) string {
	summary = strings.TrimSpace(summary)
	for _, word := range []string{"password", "secret", "token", "authorization", "cookie", "stdout", "stderr", "command output"} {
		if strings.Contains(strings.ToLower(summary), word) {
			return "sanitized evidence"
		}
	}
	if strings.ContainsAny(summary, "\r\n") {
		return "sanitized evidence"
	}
	if len(summary) > 512 {
		return summary[:512]
	}
	return summary
}

// SortedRunIDs is a small read-only helper for status tooling and tests.
