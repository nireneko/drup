// Package runstate owns the durable authority for an upgrade run. It keeps
// workflow decisions out of prompts and refuses mutations that do not belong
// to the persisted project/phase currently being executed.
package runstate

import (
	"encoding/json"
	"errors"
	"github.com/nireneko/drup/internal/inventory"
	"time"
)

const schemaVersion = 1

var (
	ErrNotFound             = errors.New("run not found")
	ErrActiveRunExists      = errors.New("an active run already exists for this project root")
	ErrInvalidTransition    = errors.New("invalid run transition")
	ErrRootMismatch         = errors.New("run does not belong to this project root")
	ErrMutationNotAllowed   = errors.New("mutation is not allowed by the active run")
	ErrCheckpointDenied     = errors.New("checkpoint commit is not authorized")
	ErrCheckpointPlanDenied = errors.New("checkpoint plan is not authorized")
	ErrInventoryIncomplete  = errors.New("run inventory snapshots are incomplete")
)

// CommitStrategy controls when a run may publish its already-validated
// working-tree changes. The empty value is intentionally normalized to none:
// an older run must never gain publication authority merely by being read by a
// newer binary.
type CommitStrategy string

const (
	CommitStrategyNone   CommitStrategy = "none"
	CommitStrategySingle CommitStrategy = "single"
	CommitStrategyPerFix CommitStrategy = "per-fix"
)

// Phase names the authoritative workflow checkpoint.
type Phase string

const (
	PhaseGitSafety     Phase = "git_safety"
	PhaseEnvironment   Phase = "environment"
	PhaseTooling       Phase = "tooling"
	PhaseInitialBackup Phase = "initial_backup"
	PhaseBaseline      Phase = "baseline"
	PhaseCustomTheme   Phase = "custom_theme"
	PhaseContribPatch  Phase = "contrib_patch"
	PhaseContribMinor  Phase = "contrib_minor"
	PhaseContribMajor  Phase = "contrib_major"
	PhaseCoreLoop      Phase = "core_loop"
	PhaseCleanup       Phase = "cleanup"
	PhaseReport        Phase = "report"
	PhaseCompleted     Phase = "completed"
)

// Status describes whether a run may advance.
type Status string

const (
	StatusActive    Status = "active"
	StatusBlocked   Status = "blocked"
	StatusCompleted Status = "completed"
	StatusAbandoned Status = "abandoned"
)

// Action is a Go-owned next step. Callers must use an action returned by the
// stored run rather than derive their own transition from conversational state.
type Action string

const (
	ActionRecordGitSafety     Action = "record_git_safety"
	ActionRecordEnvironment   Action = "record_environment"
	ActionRecordTooling       Action = "record_tooling"
	ActionRecordInitialBackup Action = "record_initial_backup"
	ActionRecordBaseline      Action = "record_baseline"
	ActionRecordCustomTheme   Action = "record_custom_theme"
	ActionRecordContribPatch  Action = "record_contrib_patch"
	ActionRecordContribMinor  Action = "record_contrib_minor"
	ActionRecordContribMajor  Action = "record_contrib_major"
	ActionRecordCoreLoop      Action = "record_core_loop"
	ActionRecordCleanup       Action = "record_cleanup"
	ActionRecordReport        Action = "record_report"
	ActionResolveBlock        Action = "resolve_block"
	ActionConfirmCoreUpgrade  Action = "core_upgrade"
	ActionConfirmRestore      Action = "restore"
)

// Evidence is append-only and stores only a safe summary plus a content hash;
// raw stdout and secret-bearing payloads are deliberately not persisted.
type Evidence struct {
	Phase          Phase     `json:"phase"`
	Action         Action    `json:"action"`
	Kind           string    `json:"kind"`
	Summary        string    `json:"summary"`
	PayloadHash    string    `json:"payload_hash,omitempty"`
	ValidationHash string    `json:"validation_hash,omitempty"`
	CandidateHash  string    `json:"candidate_hash,omitempty"`
	Paths          []string  `json:"paths,omitempty"`
	Target         string    `json:"target,omitempty"`
	CommitHash     string    `json:"commit_hash,omitempty"`
	RecordedAt     time.Time `json:"recorded_at"`
}

type PendingHuman struct {
	Reason    string    `json:"reason"`
	Target    string    `json:"target,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Run is the on-disk schema. AllowedActions is persisted, then read back as
// data, so a server restart cannot reconstruct authority from a prompt.
type Run struct {
	Version        int            `json:"version"`
	ID             string         `json:"id"`
	Root           string         `json:"project_path"`
	TargetMajor    int            `json:"target_major"`
	CommitStrategy CommitStrategy `json:"commit_strategy"`
	Scope          []string       `json:"scope,omitempty"`
	Status         Status         `json:"status"`
	Phase          Phase          `json:"phase"`
	AllowedActions []Action       `json:"allowed_actions"`
	Evidence       []Evidence     `json:"evidence"`
	PendingHuman   []PendingHuman `json:"pending_human,omitempty"`
	Confirmations  []Action       `json:"confirmations,omitempty"`
	// CheckpointPlan is the durable, resumable operational boundary for the
	// current phase. It deliberately lives in Run: a second state file would
	// allow a restarted caller to derive authority from stale prompt state.
	CheckpointPlan *CheckpointPlan `json:"checkpoint_plan,omitempty"`
	// CheckpointHistory keeps completed plans observable after the run advances
	// into its next phase. It is append-only control evidence, not a second
	// transition machine.
	CheckpointHistory []CheckpointPlan `json:"checkpoint_history,omitempty"`
	// InventoryBaseline and InventoryFinal are immutable read-only captures used
	// to regenerate reports without re-scanning a changed project.
	InventoryBaseline *inventory.Inventory `json:"inventory_baseline,omitempty"`
	InventoryFinal    *inventory.Inventory `json:"inventory_final,omitempty"`
	// ContribPlan is the sanitized, read-only Composer plan for the current
	// immediate core-major cycle. It is evidence, not transition authority.
	ContribPlan json.RawMessage `json:"contrib_plan,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// CheckpointStepName is a fixed command boundary. Callers cannot invent an
// arbitrary shell step; the executor maps these names to argv-only adapters.
type CheckpointStepName string

const (
	CheckpointStepBackup       CheckpointStepName = "backup"
	CheckpointStepUpdate       CheckpointStepName = "update"
	CheckpointStepDatabase     CheckpointStepName = "database_update"
	CheckpointStepCacheRebuild CheckpointStepName = "cache_rebuild"
	CheckpointStepSiteStatus   CheckpointStepName = "status"
	CheckpointStepValidation   CheckpointStepName = "validation"
	CheckpointStepConfigExport CheckpointStepName = "config_export"
	CheckpointStepSmoke        CheckpointStepName = "smoke"
)

type CheckpointStepStatus string

const (
	CheckpointStepPending     CheckpointStepStatus = "pending"
	CheckpointStepRunning     CheckpointStepStatus = "running"
	CheckpointStepSucceeded   CheckpointStepStatus = "succeeded"
	CheckpointStepFailed      CheckpointStepStatus = "failed"
	CheckpointStepUnavailable CheckpointStepStatus = "unavailable"
)

// CheckpointStepEvidence intentionally excludes command output. Output can
// contain credentials, URLs, and project data; a digest permits correlation
// without making the run record a secret store.
type CheckpointStepEvidence struct {
	CommandHash string `json:"command_hash,omitempty"`
	OutputHash  string `json:"output_hash,omitempty"`
	// CandidateHash is set only by the independent validation step after the
	// candidate has been captured both before and after validation. It lets a
	// restarted executor close the durable crash window without inferring that
	// a previously successful validator still applies.
	CandidateHash string        `json:"candidate_hash,omitempty"`
	ExitCode      int           `json:"exit_code"`
	Duration      time.Duration `json:"duration_ns,omitempty"`
	Paths         []string      `json:"paths,omitempty"`
}

type CheckpointStep struct {
	Name     CheckpointStepName      `json:"name"`
	Status   CheckpointStepStatus    `json:"status"`
	Evidence *CheckpointStepEvidence `json:"evidence,omitempty"`
}

// CheckpointPlan binds an operational checkpoint to one run phase and one
// target-major. A contrib major plan is intentionally cardinality-one.
type CheckpointPlan struct {
	Phase               Phase            `json:"phase"`
	TargetMajor         int              `json:"target_major"`
	Targets             []string         `json:"targets"`
	Paths               []string         `json:"paths"`
	BackupID            string           `json:"backup_id,omitempty"`
	CandidateHash       string           `json:"candidate_hash,omitempty"`
	RequireConfigExport bool             `json:"require_config_export"`
	SmokeCommands       [][]string       `json:"smoke_commands,omitempty"`
	Steps               []CheckpointStep `json:"steps"`
	CompletedAt         time.Time        `json:"completed_at,omitempty"`
}

type CheckpointPlanInput struct {
	Phase               Phase
	TargetMajor         int
	Targets             []string
	Paths               []string
	RequireConfigExport bool
	SmokeCommands       [][]string
}

type CreateInput struct {
	ID             string
	TargetMajor    int
	CommitStrategy CommitStrategy
	Scope          []string
}

type RecordInput struct {
	Action  Action
	Kind    string
	Summary string
	Payload json.RawMessage
	// ValidationHash, CandidateHash and Paths bind independently observed
	// validation to the exact candidate a later checkpoint may publish.
	ValidationHash string
	CandidateHash  string
	Paths          []string
	Target         string
}

// CheckpointInput is the immutable binding checked before a commit is
// exposed. The application layer computes CandidateHash from the current git
// diff; runstate only compares it with persisted validator evidence.
type CheckpointInput struct {
	Strategy       CommitStrategy
	Scope          []string
	Paths          []string
	ValidationHash string
	CandidateHash  string
	Target         string
}

// Store is project-root scoped. The caller must pass the canonical root from
// session.CanonicalRoot; this package persists and compares that exact value.
