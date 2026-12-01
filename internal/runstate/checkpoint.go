package runstate

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *Store) BeginCheckpointPlan(id string, input CheckpointPlanInput) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if err := validateCheckpointPlan(run, input); err != nil {
		return Run{}, err
	}
	plan := checkpointPlanFromInput(input)
	if run.CheckpointPlan != nil {
		if !sameCheckpointIdentity(*run.CheckpointPlan, plan) {
			if run.CheckpointPlan.CompletedAt.IsZero() {
				return Run{}, fmt.Errorf("%w: existing plan identity differs", ErrCheckpointPlanDenied)
			}
			run.CheckpointHistory = append(run.CheckpointHistory, *run.CheckpointPlan)
			run.CheckpointPlan = &plan
			run.UpdatedAt = time.Now().UTC()
			if err := s.writeLocked(run); err != nil {
				return Run{}, err
			}
			return run, nil
		}
		return run, nil
	}
	run.CheckpointPlan = &plan
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

// RecordCheckpointStep persists every executor transition. Failed and
// unavailable are terminal states: retrying them blindly would turn an
// ambiguous external outcome into a duplicated mutation.
func (s *Store) RecordCheckpointStep(id string, name CheckpointStepName, status CheckpointStepStatus, evidence *CheckpointStepEvidence) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.CheckpointPlan == nil {
		return Run{}, fmt.Errorf("%w: no active checkpoint plan", ErrCheckpointPlanDenied)
	}
	if status != CheckpointStepRunning && status != CheckpointStepSucceeded && status != CheckpointStepFailed && status != CheckpointStepUnavailable {
		return Run{}, fmt.Errorf("%w: invalid checkpoint step status %q", ErrCheckpointPlanDenied, status)
	}
	for i := range run.CheckpointPlan.Steps {
		step := &run.CheckpointPlan.Steps[i]
		if step.Name != name {
			continue
		}
		for previous := 0; previous < i; previous++ {
			prior := run.CheckpointPlan.Steps[previous]
			if prior.Status != CheckpointStepSucceeded {
				return Run{}, fmt.Errorf("%w: prior checkpoint step %s is %s", ErrCheckpointPlanDenied, prior.Name, prior.Status)
			}
		}
		if step.Status == CheckpointStepSucceeded || step.Status == CheckpointStepFailed || step.Status == CheckpointStepUnavailable {
			return Run{}, fmt.Errorf("%w: checkpoint step %s is terminal (%s)", ErrCheckpointPlanDenied, name, step.Status)
		}
		if status != CheckpointStepRunning && step.Status != CheckpointStepRunning {
			return Run{}, fmt.Errorf("%w: checkpoint step %s must be persisted running first", ErrCheckpointPlanDenied, name)
		}
		step.Status = status
		step.Evidence = cloneCheckpointEvidence(evidence)
		run.UpdatedAt = time.Now().UTC()
		if err := s.writeLocked(run); err != nil {
			return Run{}, err
		}
		return run, nil
	}
	return Run{}, fmt.Errorf("%w: unknown checkpoint step %s", ErrCheckpointPlanDenied, name)
}

// BindCheckpointBackup attaches the observed backup identity to the plan.
// The executor must call it immediately after the backup succeeds, before it
// starts any mutation, so a restart can never use a merely "latest" backup.
func (s *Store) BindCheckpointBackup(id, backupID string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.CheckpointPlan == nil || strings.TrimSpace(backupID) == "" {
		return Run{}, fmt.Errorf("%w: checkpoint plan and backup_id are required", ErrCheckpointPlanDenied)
	}
	if run.CheckpointPlan.BackupID != "" && run.CheckpointPlan.BackupID != backupID {
		return Run{}, fmt.Errorf("%w: backup_id is already bound to this checkpoint", ErrCheckpointPlanDenied)
	}
	run.CheckpointPlan.BackupID = backupID
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

// ResumeUnavailableCheckpoint is an explicit recovery boundary. Only steps
// known to be unavailable become pending again; failed and in-flight effects
// remain blocked because retrying them could duplicate a mutation.
func (s *Store) ResumeUnavailableCheckpoint(id string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.CheckpointPlan == nil || !run.CheckpointPlan.CompletedAt.IsZero() {
		return Run{}, fmt.Errorf("%w: no resumable checkpoint plan", ErrCheckpointPlanDenied)
	}
	resumed := false
	for i := range run.CheckpointPlan.Steps {
		step := &run.CheckpointPlan.Steps[i]
		if step.Status == CheckpointStepUnavailable {
			step.Status = CheckpointStepPending
			step.Evidence = nil
			resumed = true
		}
	}
	if !resumed {
		return Run{}, fmt.Errorf("%w: only unavailable checkpoint steps may be resumed", ErrCheckpointPlanDenied)
	}
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

// CompleteCheckpointPlan stores the candidate identity recomputed by the
// executor only after every required independent step completed. It does not
// publish a commit; CheckpointCommit remains the sole publication boundary.
func (s *Store) CompleteCheckpointPlan(id, candidateHash string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.CheckpointPlan == nil {
		return Run{}, fmt.Errorf("%w: no active checkpoint plan", ErrCheckpointPlanDenied)
	}
	plan := run.CheckpointPlan
	if plan.BackupID == "" {
		return Run{}, fmt.Errorf("%w: backup_id is required", ErrCheckpointPlanDenied)
	}
	if strings.TrimSpace(candidateHash) == "" {
		return Run{}, fmt.Errorf("%w: recomputed candidate hash is required", ErrCheckpointPlanDenied)
	}
	for _, step := range plan.Steps {
		if step.Name == CheckpointStepSmoke && step.Status == CheckpointStepPending {
			continue // smoke is optional when no configured allowlisted command exists.
		}
		if step.Status != CheckpointStepSucceeded {
			return Run{}, fmt.Errorf("%w: required checkpoint step %s is %s", ErrCheckpointPlanDenied, step.Name, step.Status)
		}
		if step.Evidence == nil || !sameStrings(step.Evidence.Paths, plan.Paths) {
			return Run{}, fmt.Errorf("%w: checkpoint step %s is missing deterministic evidence paths", ErrCheckpointPlanDenied, step.Name)
		}
		if step.Name == CheckpointStepValidation && (strings.TrimSpace(step.Evidence.CommandHash) == "" || strings.TrimSpace(step.Evidence.OutputHash) == "") {
			return Run{}, fmt.Errorf("%w: checkpoint step validation is missing independent validation evidence", ErrCheckpointPlanDenied)
		}
		if step.Name == CheckpointStepValidation && strings.TrimSpace(step.Evidence.CandidateHash) == "" {
			return Run{}, fmt.Errorf("%w: checkpoint step validation is missing its candidate identity", ErrCheckpointPlanDenied)
		}
	}
	plan.CandidateHash = candidateHash
	plan.CompletedAt = time.Now().UTC()
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func validateCheckpointPlan(run Run, input CheckpointPlanInput) error {
	if run.Status != StatusActive || input.Phase != run.Phase || !checkpointPhase(input.Phase) {
		return fmt.Errorf("%w: checkpoint phase does not match active run phase", ErrCheckpointPlanDenied)
	}
	if input.TargetMajor != run.TargetMajor || input.TargetMajor < 1 {
		return fmt.Errorf("%w: target major does not match run", ErrCheckpointPlanDenied)
	}
	if len(input.Targets) == 0 || len(input.Paths) == 0 {
		return fmt.Errorf("%w: targets and paths are required", ErrCheckpointPlanDenied)
	}
	if err := validateCheckpointStrings(input.Targets, false); err != nil {
		return err
	}
	if err := validateCheckpointStrings(input.Paths, true); err != nil {
		return err
	}
	if input.Phase == PhaseContribMajor && len(input.Targets) != 1 {
		return fmt.Errorf("%w: contrib major checkpoints require exactly one target", ErrCheckpointPlanDenied)
	}
	return nil
}

func validateCheckpointStrings(values []string, paths bool) error {
	canonical := normalizedCheckpointStrings(values)
	for i, value := range canonical {
		if value == "" {
			return fmt.Errorf("%w: checkpoint values may not be empty", ErrCheckpointPlanDenied)
		}
		if i > 0 && canonical[i-1] == value {
			return fmt.Errorf("%w: duplicate checkpoint value %q", ErrCheckpointPlanDenied, value)
		}
		if paths && (value == ".." || strings.HasPrefix(value, "../") || filepath.IsAbs(value)) {
			return fmt.Errorf("%w: unsafe checkpoint path %q", ErrCheckpointPlanDenied, value)
		}
	}
	return nil
}

func checkpointPhase(phase Phase) bool {
	switch phase {
	case PhaseCustomTheme, PhaseContribPatch, PhaseContribMinor, PhaseContribMajor, PhaseCoreLoop, PhaseCleanup:
		return true
	default:
		return false
	}
}

func checkpointPlanFromInput(input CheckpointPlanInput) CheckpointPlan {
	steps := []CheckpointStep{
		{Name: CheckpointStepBackup, Status: CheckpointStepPending},
		{Name: CheckpointStepDatabase, Status: CheckpointStepPending},
		{Name: CheckpointStepCacheRebuild, Status: CheckpointStepPending},
		{Name: CheckpointStepSiteStatus, Status: CheckpointStepPending},
	}
	if input.Phase == PhaseContribPatch || input.Phase == PhaseContribMinor || input.Phase == PhaseContribMajor {
		steps = append([]CheckpointStep{{Name: CheckpointStepUpdate, Status: CheckpointStepPending}}, steps...)
	}
	if input.RequireConfigExport {
		steps = append(steps, CheckpointStep{Name: CheckpointStepConfigExport, Status: CheckpointStepPending})
	}
	if len(input.SmokeCommands) > 0 {
		steps = append(steps, CheckpointStep{Name: CheckpointStepSmoke, Status: CheckpointStepPending})
	}
	// Config export can mutate the candidate. It must precede validation so
	// validation and the final Git identity both describe the same bytes.
	steps = append(steps, CheckpointStep{Name: CheckpointStepValidation, Status: CheckpointStepPending})
	return CheckpointPlan{Phase: input.Phase, TargetMajor: input.TargetMajor, Targets: normalizedCheckpointStrings(input.Targets), Paths: normalizedCheckpointStrings(input.Paths), RequireConfigExport: input.RequireConfigExport, SmokeCommands: cloneCommandVectors(input.SmokeCommands), Steps: steps}
}

func normalizedCheckpointStrings(values []string) []string {
	result := append([]string(nil), values...)
	for i := range result {
		result[i] = strings.TrimSpace(result[i])
	}
	sort.Strings(result)
	return result
}

func sameCheckpointIdentity(left, right CheckpointPlan) bool {
	return left.Phase == right.Phase && left.TargetMajor == right.TargetMajor && left.RequireConfigExport == right.RequireConfigExport && sameStrings(left.Targets, right.Targets) && sameStrings(left.Paths, right.Paths) && sameCommandVectors(left.SmokeCommands, right.SmokeCommands)
}

func cloneCommandVectors(commands [][]string) [][]string {
	result := make([][]string, len(commands))
	for i := range commands {
		result[i] = append([]string(nil), commands[i]...)
	}
	return result
}

func sameCommandVectors(left, right [][]string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !sameStrings(left[i], right[i]) {
			return false
		}
	}
	return true
}

func cloneCheckpointEvidence(value *CheckpointStepEvidence) *CheckpointStepEvidence {
	if value == nil {
		return nil
	}
	copy := *value
	copy.Paths = append([]string(nil), value.Paths...)
	return &copy
}

// AuthorizeCheckpoint proves that a proposed commit still represents the
// independently validated candidate. It never performs a git effect.
func (s *Store) AuthorizeCheckpoint(id string, input CheckpointInput) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if err := authorizeCheckpoint(run, input); err != nil {
		return Run{}, err
	}
	return run, nil
}

// RecordCheckpoint persists the successful publication receipt. Callers must
// invoke it immediately after the scoped git commit and treat a persistence
// failure as ambiguous rather than retrying the commit blindly.
func (s *Store) RecordCheckpoint(id string, input CheckpointInput, commitHash string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if err := authorizeCheckpoint(run, input); err != nil {
		return Run{}, err
	}
	run.Evidence = append(run.Evidence, Evidence{
		Phase: run.Phase, Action: "checkpoint_commit", Kind: "checkpoint_commit",
		Summary: "validated checkpoint commit", PayloadHash: hashPayload(json.RawMessage(fmt.Sprintf(`{"commit_hash":%q}`, commitHash))),
		ValidationHash: input.ValidationHash, CandidateHash: input.CandidateHash,
		Paths: append([]string(nil), input.Paths...), Target: input.Target, CommitHash: commitHash, RecordedAt: time.Now().UTC(),
	})
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func authorizeCheckpoint(run Run, input CheckpointInput) error {
	if run.Status != StatusActive {
		return fmt.Errorf("%w: run is %s", ErrCheckpointDenied, run.Status)
	}
	strategy := normalizedCommitStrategy(input.Strategy)
	if strategy != run.CommitStrategy {
		return fmt.Errorf("%w: strategy %q does not match run strategy %q", ErrCheckpointDenied, strategy, run.CommitStrategy)
	}
	// A no-commit policy remains compatible for phases that Phase 7 does not
	// govern. Once an operational checkpoint exists (or is the active phase),
	// it is still a publication decision and must prove the same validated
	// boundary before reporting an unpublished outcome.
	checkpointRequired := checkpointPhase(run.Phase) || len(checkpointPlans(run)) > 0
	if strategy == CommitStrategyNone && !checkpointRequired {
		return nil
	}
	if strategy == CommitStrategySingle && run.Phase != PhaseReport {
		return fmt.Errorf("%w: single strategy may commit only at final report", ErrCheckpointDenied)
	}
	if strings.TrimSpace(input.ValidationHash) == "" || strings.TrimSpace(input.CandidateHash) == "" || len(input.Paths) == 0 {
		return fmt.Errorf("%w: validation_hash, candidate_hash and paths are required", ErrCheckpointDenied)
	}
	if !sameStrings(input.Scope, run.Scope) {
		return fmt.Errorf("%w: checkpoint scope differs from run scope", ErrCheckpointDenied)
	}
	for i := len(run.Evidence) - 1; i >= 0; i-- {
		evidence := run.Evidence[i]
		if evidence.Kind != "validation" || evidence.ValidationHash != input.ValidationHash {
			continue
		}
		if evidence.CandidateHash != input.CandidateHash || !sameStrings(evidence.Paths, input.Paths) || evidence.Target != input.Target {
			return fmt.Errorf("%w: validation evidence is stale or belongs to another target/path set", ErrCheckpointDenied)
		}
		if !completedCheckpointForEvidence(run, evidence) {
			return fmt.Errorf("%w: completed operational checkpoint does not match validation evidence", ErrCheckpointDenied)
		}
		return nil
	}
	return fmt.Errorf("%w: no matching independent validation evidence", ErrCheckpointDenied)
}

// authorizeCheckpointProgress keeps Phase 7 operational phases from moving
// forward on a conversational claim. The final independent validator must
// bind its evidence to the exact candidate completed by the persisted plan.
func authorizeCheckpointProgress(run Run, input RecordInput) error {
	if input.Kind != "validation" || strings.TrimSpace(input.ValidationHash) == "" || strings.TrimSpace(input.CandidateHash) == "" || len(input.Paths) == 0 || strings.TrimSpace(input.Target) == "" {
		return fmt.Errorf("%w: operational phase progress requires independent validation bound to a completed checkpoint", ErrCheckpointPlanDenied)
	}
	for _, plan := range checkpointPlans(run) {
		if plan.Phase != run.Phase || !checkpointPlanComplete(plan) {
			continue
		}
		if plan.CandidateHash == input.CandidateHash && sameStrings(plan.Paths, input.Paths) && input.Target == strconv.Itoa(plan.TargetMajor) {
			return nil
		}
	}
	return fmt.Errorf("%w: validation does not match the completed checkpoint candidate", ErrCheckpointPlanDenied)
}

func completedCheckpointForEvidence(run Run, evidence Evidence) bool {
	for _, plan := range checkpointPlans(run) {
		if plan.Phase != evidence.Phase || !checkpointPlanComplete(plan) {
			continue
		}
		if plan.CandidateHash == evidence.CandidateHash && sameStrings(plan.Paths, evidence.Paths) && evidence.Target == strconv.Itoa(plan.TargetMajor) {
			return true
		}
	}
	return false
}

func checkpointPlans(run Run) []CheckpointPlan {
	plans := append([]CheckpointPlan(nil), run.CheckpointHistory...)
	if run.CheckpointPlan != nil {
		plans = append(plans, *run.CheckpointPlan)
	}
	return plans
}

func checkpointPlanComplete(plan CheckpointPlan) bool {
	if plan.BackupID == "" || plan.CandidateHash == "" || plan.CompletedAt.IsZero() {
		return false
	}
	for _, step := range plan.Steps {
		if step.Name == CheckpointStepSmoke && step.Status == CheckpointStepPending {
			continue
		}
		if step.Status != CheckpointStepSucceeded {
			return false
		}
		if step.Evidence == nil || !sameStrings(step.Evidence.Paths, plan.Paths) {
			return false
		}
		if step.Name == CheckpointStepValidation && (strings.TrimSpace(step.Evidence.CommandHash) == "" || strings.TrimSpace(step.Evidence.OutputHash) == "") {
			return false
		}
		if step.Name == CheckpointStepValidation && strings.TrimSpace(step.Evidence.CandidateHash) == "" {
			return false
		}
	}
	return true
}
