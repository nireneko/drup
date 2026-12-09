package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nireneko/drup/internal/audit"
	"github.com/nireneko/drup/internal/mcp"
	"github.com/nireneko/drup/internal/operation"
	"github.com/nireneko/drup/internal/runstate"
	"github.com/nireneko/drup/internal/session"
)

// writeFreshBackupManifest writes a minimal backup manifest that
// backup.Manager.List can parse, timestamped "now" so it always satisfies
// the backup-freshness gate regardless of when the session opened.
func writeFreshBackupManifest(t *testing.T, projectDir string) {
	t.Helper()
	dir := filepath.Join(projectDir, ".drup", "backups", "test-backup")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := map[string]interface{}{
		"backup_id":    "test-backup",
		"created_at":   time.Now().UTC().Format(time.RFC3339Nano),
		"project_path": projectDir,
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func createRunAtReportPhase(t *testing.T, root string) string {
	t.Helper()
	store := runstate.NewStore(root)
	run, err := store.Create(runstate.CreateInput{ID: "run-guard", TargetMajor: 11})
	if err != nil {
		t.Fatal(err)
	}
	for run.Phase != runstate.PhaseReport {
		run, err = advanceGuardRunForCheckpointTest(store, run)
		if err != nil {
			t.Fatal(err)
		}
	}
	return run.ID
}

func advanceGuardRunForCheckpointTest(store *runstate.Store, run runstate.Run) (runstate.Run, error) {
	if !isOperationalCheckpointPhaseForTest(run.Phase) {
		return store.Record(run.ID, runstate.RecordInput{Action: run.AllowedActions[0], Kind: "test", Summary: "checkpoint"})
	}
	planRun, err := store.BeginCheckpointPlan(run.ID, runstate.CheckpointPlanInput{Phase: run.Phase, TargetMajor: run.TargetMajor, Targets: []string{"drupal/example"}, Paths: []string{"composer.json"}, RequireConfigExport: true})
	if err != nil {
		return runstate.Run{}, err
	}
	candidate := "guard-candidate-" + string(run.Phase)
	for _, step := range planRun.CheckpointPlan.Steps {
		if _, err = store.RecordCheckpointStep(run.ID, step.Name, runstate.CheckpointStepRunning, nil); err != nil {
			return runstate.Run{}, err
		}
		if step.Name == runstate.CheckpointStepBackup {
			if _, err = store.BindCheckpointBackup(run.ID, "guard-backup-"+string(run.Phase)); err != nil {
				return runstate.Run{}, err
			}
		}
		evidence := &runstate.CheckpointStepEvidence{CommandHash: "command-" + string(step.Name), OutputHash: "output-" + string(step.Name), CandidateHash: candidate, Paths: []string{"composer.json"}}
		if _, err = store.RecordCheckpointStep(run.ID, step.Name, runstate.CheckpointStepSucceeded, evidence); err != nil {
			return runstate.Run{}, err
		}
	}
	if _, err = store.CompleteCheckpointPlan(run.ID, candidate); err != nil {
		return runstate.Run{}, err
	}
	return store.Record(run.ID, runstate.RecordInput{Action: run.AllowedActions[0], Kind: "validation", Summary: "independent", ValidationHash: "guard-validation-" + string(run.Phase), CandidateHash: candidate, Paths: []string{"composer.json"}, Target: "11"})
}

func TestGuardedCall_ConfirmedRequestIsDeduplicatedWithoutSecondAuditOrCapUse(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	writeFreshBackupManifest(t, dir)
	if _, err := session.Open(dir); err != nil {
		t.Fatal(err)
	}
	runID := createRunAtReportPhase(t, dir)

	calls := 0
	handler := func(json.RawMessage) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"success":true,"report":"written"}`), nil
	}
	args := json.RawMessage(`{"project_path":` + jsonStr(dir) + `,"run_id":` + jsonStr(runID) + `,"request_id":"request-1"}`)
	spec, _ := mcp.ToolSpecByName("generate_report")
	first, err := guardedSpecCall(spec, args, handler)
	if err != nil {
		t.Fatalf("first guardedCall() error = %v", err)
	}
	second, err := guardedSpecCall(spec, args, handler)
	if err != nil {
		t.Fatalf("second guardedCall() error = %v", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}
	if string(second) != string(first) {
		t.Fatalf("second result = %s, want stored %s", second, first)
	}
	records, err := audit.ReadAll(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("audit records = %d, want 1", len(records))
	}
}

func TestGuardedSpecCall_RefusesMutationWithoutPersistedRun(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	writeFreshBackupManifest(t, dir)
	if _, err := session.Open(dir); err != nil {
		t.Fatal(err)
	}
	spec, ok := mcp.ToolSpecByName("generate_report")
	if !ok {
		t.Fatal("missing generate_report descriptor")
	}
	_, err := guardedSpecCall(spec, json.RawMessage(`{"project_path":`+jsonStr(dir)+`,"request_id":"no-run"}`), func(json.RawMessage) (json.RawMessage, error) {
		t.Fatal("handler must not run without a persisted run")
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "run_id") {
		t.Fatalf("guardedSpecCall() error = %v, want run_id refusal", err)
	}
}

func TestGuardedCall_RequiresRequestIDBeforeForcedDryRunPolicy(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	spec, ok := mcp.ToolSpecByName("core_upgrade_apply")
	if !ok {
		t.Fatal("missing core_upgrade_apply descriptor")
	}
	_, err := guardedSpecCall(spec, json.RawMessage(`{"project_path":`+jsonStr(dir)+`}`), func(json.RawMessage) (json.RawMessage, error) {
		t.Fatal("handler must not run without request_id")
		return nil, nil
	})
	if err == nil || !strings.Contains(err.Error(), "request_id is required") {
		t.Fatalf("guardedSpecCall() error = %v, want missing request_id refusal", err)
	}
}

func TestGuardedCall_RejectsRequestIDReusedForDifferentOperation(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	writeFreshBackupManifest(t, dir)
	if _, err := session.Open(dir); err != nil {
		t.Fatal(err)
	}
	runID := createRunAtReportPhase(t, dir)
	handler := func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{"success":true}`), nil }
	spec, _ := mcp.ToolSpecByName("generate_report")
	if _, err := guardedSpecCall(spec, json.RawMessage(`{"project_path":`+jsonStr(dir)+`,"run_id":`+jsonStr(runID)+`,"request_id":"request-1","report_type":"json"}`), handler); err != nil {
		t.Fatal(err)
	}
	_, err := guardedSpecCall(spec, json.RawMessage(`{"project_path":`+jsonStr(dir)+`,"run_id":`+jsonStr(runID)+`,"request_id":"request-1","report_type":"markdown"}`), handler)
	if !errors.Is(err, operation.ErrIdentityMismatch) {
		t.Fatalf("reused request error = %v, want ErrIdentityMismatch", err)
	}
}

func TestGuardedCall_UnknownBlocksEquivalentUntilObservableReconciliation(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	writeFreshBackupManifest(t, dir)
	if _, err := session.Open(dir); err != nil {
		t.Fatal(err)
	}
	runID := createRunAtReportPhase(t, dir)
	calls := 0
	handler := func(json.RawMessage) (json.RawMessage, error) {
		calls++
		return nil, context.DeadlineExceeded
	}
	args := json.RawMessage(`{"project_path":` + jsonStr(dir) + `,"run_id":` + jsonStr(runID) + `,"request_id":"request-1"}`)
	spec, _ := mcp.ToolSpecByName("generate_report")
	_, err := guardedSpecCall(spec, args, handler)
	if !operation.IsUnknown(err) {
		t.Fatalf("timeout error = %v, want unknown outcome", err)
	}
	_, err = guardedSpecCall(spec, json.RawMessage(`{"project_path":`+jsonStr(dir)+`,"run_id":`+jsonStr(runID)+`,"request_id":"request-2"}`), handler)
	if !errors.Is(err, operation.ErrEquivalentUnknown) {
		t.Fatalf("equivalent retry error = %v, want ErrEquivalentUnknown", err)
	}
	if calls != 1 {
		t.Fatalf("handler calls = %d, want 1", calls)
	}

	if err := os.WriteFile(filepath.Join(dir, "drup-report.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := realHandleOperationReconcile(json.RawMessage(`{"project_path":` + jsonStr(dir) + `,"run_id":` + jsonStr(runID) + `,"request_id":"request-1","evidence_path":"drup-report.json"}`)); err != nil {
		t.Fatalf("realHandleOperationReconcile() error = %v", err)
	}
	if _, err := guardedSpecCall(spec, json.RawMessage(`{"project_path":`+jsonStr(dir)+`,"run_id":`+jsonStr(runID)+`,"request_id":"request-2"}`), func(json.RawMessage) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{"success":true}`), nil
	}); err != nil {
		t.Fatalf("retry after reconciliation error = %v", err)
	}
}

func TestGuardedCall_MatchingSessionWithFreshBackupAllowsAndAudits(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	writeFreshBackupManifest(t, dir)
	if _, err := session.Open(dir); err != nil {
		t.Fatalf("session.Open error: %v", err)
	}

	called := false
	handler := func(args json.RawMessage) (json.RawMessage, error) {
		called = true
		return json.Marshal(map[string]interface{}{"commit_hash": "deadbeef"})
	}

	args := json.RawMessage(`{"project_path":` + jsonStr(dir) + `}`)
	if _, err := guardedCall("apply_patch", args, handler); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("expected the handler to run when session and backup are both fresh")
	}

	records, err := audit.ReadAll(dir)
	if err != nil {
		t.Fatalf("audit.ReadAll error: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("len(records) = %d, want 1", len(records))
	}
	if records[0].Result != audit.ResultSuccess {
		t.Errorf("Result = %q, want %q", records[0].Result, audit.ResultSuccess)
	}
	if records[0].CommitHash != "deadbeef" {
		t.Errorf("CommitHash = %q, want deadbeef (extracted from the handler's result)", records[0].CommitHash)
	}
	if records[0].Tool != "apply_patch" {
		t.Errorf("Tool = %q, want apply_patch", records[0].Tool)
	}
}

func TestGuardedCall_MatchingSessionWithoutFreshBackupRefusesNamingTestBackupCreate(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	// No backup manifest written at all.
	if _, err := session.Open(dir); err != nil {
		t.Fatalf("session.Open error: %v", err)
	}

	called := false
	handler := func(args json.RawMessage) (json.RawMessage, error) {
		called = true
		return json.Marshal(map[string]interface{}{})
	}

	args := json.RawMessage(`{"project_path":` + jsonStr(dir) + `}`)
	_, err := guardedCall("apply_patch", args, handler)
	if err == nil {
		t.Fatal("expected refusal without a fresh backup")
	}
	if !strings.Contains(err.Error(), "test_backup_create") {
		t.Errorf("error %q does not name test_backup_create", err.Error())
	}
	if called {
		t.Error("handler must not run when the backup-freshness gate refuses")
	}

	records, err := audit.ReadAll(dir)
	if err != nil {
		t.Fatalf("audit.ReadAll error: %v", err)
	}
	if len(records) != 1 || records[0].Result != audit.ResultFailure {
		t.Fatalf("expected exactly one failure record for the backup refusal, got %+v", records)
	}
}

func TestGuardedCall_SessionRefusalWithoutSessionIsAudited(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)

	handler := func(args json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]interface{}{})
	}
	args := json.RawMessage(`{"project_path":` + jsonStr(dir) + `}`)
	_, err := guardedCall("apply_patch", args, handler)
	if err == nil {
		t.Fatal("expected refusal without a bound session")
	}

	records, err := audit.ReadAll(dir)
	if err != nil {
		t.Fatalf("audit.ReadAll error: %v", err)
	}
	if len(records) != 1 || records[0].Result != audit.ResultFailure {
		t.Fatalf("expected exactly one failure record for the session refusal, got %+v", records)
	}
}

func TestGuardedCall_ForceDryRunWithoutSessionSkipsBackupAndCapGates(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	// No backup manifest present at all — the force-dry-run-without-session
	// path must not be gated by backup-freshness, only by the session guard
	// itself (which already forces dry_run).

	called := false
	handler := func(args json.RawMessage) (json.RawMessage, error) {
		called = true
		var fields map[string]interface{}
		if err := json.Unmarshal(args, &fields); err != nil {
			t.Fatal(err)
		}
		if fields["dry_run"] != true {
			t.Error("expected dry_run to be forced to true")
		}
		return json.Marshal(map[string]interface{}{"success": true})
	}

	args := json.RawMessage(`{"project_path":` + jsonStr(dir) + `}`)
	if _, err := guardedCall("core_upgrade_apply", args, handler); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("expected the handler to run in forced dry-run mode")
	}
}

func TestGuardedCall_CapReachedRefusesWithCount(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	writeFreshBackupManifest(t, dir)
	if err := os.WriteFile(filepath.Join(dir, ".drup", "config.json"), []byte(`{"mutation_cap_per_session":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := session.Open(dir); err != nil {
		t.Fatalf("session.Open error: %v", err)
	}

	handler := func(args json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(map[string]interface{}{})
	}
	args := json.RawMessage(`{"project_path":` + jsonStr(dir) + `}`)

	if _, err := guardedCall("apply_patch", args, handler); err != nil {
		t.Fatalf("first call should be allowed under the cap: %v", err)
	}
	_, err := guardedCall("apply_patch", args, handler)
	if err == nil {
		t.Fatal("expected the second call to refuse — the configured cap of 1 was reached")
	}
	if !strings.Contains(err.Error(), "1") {
		t.Errorf("error %q does not name the cap/count", err.Error())
	}
}

func TestGuardedSpecCall_CoreUpgradeDryRunAllowedWithoutConfirmation(t *testing.T) {
	resetSessionForTest(t)
	dir := newDrupalProjectDir(t)
	writeFreshBackupManifest(t, dir)
	if _, err := session.Open(dir); err != nil {
		t.Fatal(err)
	}
	store := runstate.NewStore(dir)
	run, err := store.Create(runstate.CreateInput{ID: "run-core-dry", TargetMajor: 11})
	if err != nil {
		t.Fatal(err)
	}
	for run.Phase != runstate.PhaseCoreLoop {
		run, err = advanceGuardRunForCheckpointTest(store, run)
		if err != nil {
			t.Fatal(err)
		}
	}
	runID := run.ID
	spec, ok := mcp.ToolSpecByName("core_upgrade_apply")
	if !ok {
		t.Fatal("missing core_upgrade_apply descriptor")
	}
	handler := func(json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"success":true,"dry_run":true}`), nil
	}

	// Non-dry-run without ActionConfirmCoreUpgrade must still be refused.
	nonDryArgs := json.RawMessage(`{"project_path":` + jsonStr(dir) + `,"run_id":` + jsonStr(runID) + `,"request_id":"req-apply"}`)
	if _, err := guardedSpecCall(spec, nonDryArgs, handler); err == nil {
		t.Fatal("expected non-dry-run core_upgrade_apply without confirmation to be refused")
	}

	// Explicit dry_run:true in PhaseCoreLoop must succeed without ActionConfirmCoreUpgrade.
	dryArgs := json.RawMessage(`{"project_path":` + jsonStr(dir) + `,"run_id":` + jsonStr(runID) + `,"request_id":"req-dry","dry_run":true}`)
	if _, err := guardedSpecCall(spec, dryArgs, handler); err != nil {
		t.Fatalf("dry_run core_upgrade_apply in core_loop failed: %v", err)
	}
}
