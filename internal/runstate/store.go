package runstate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nireneko/drup/internal/atomicfile"
	"github.com/nireneko/drup/internal/backup"
)

type Store struct{ root string }

func NewStore(root string) *Store { return &Store{root: root} }

func (s *Store) Root() string          { return s.root }
func (s *Store) dir() string           { return filepath.Join(s.root, ".drup", "runs") }
func (s *Store) path(id string) string { return filepath.Join(s.dir(), id+".json") }

var storeMu sync.Mutex

func (s *Store) Create(input CreateInput) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	if err := validateCreate(input); err != nil {
		return Run{}, err
	}
	if err := s.ensureDir(); err != nil {
		return Run{}, err
	}
	if _, err := os.Stat(s.path(input.ID)); err == nil {
		return Run{}, fmt.Errorf("%w: %s", ErrActiveRunExists, input.ID)
	} else if !os.IsNotExist(err) {
		return Run{}, err
	}
	if active, err := s.activeLocked(); err != nil {
		return Run{}, err
	} else if active != "" {
		return Run{}, fmt.Errorf("%w: %s", ErrActiveRunExists, active)
	}
	now := time.Now().UTC()
	run := Run{Version: schemaVersion, ID: input.ID, Root: s.root, TargetMajor: input.TargetMajor, CommitStrategy: normalizedCommitStrategy(input.CommitStrategy), Scope: append([]string(nil), input.Scope...), Status: StatusActive, Phase: PhaseGitSafety, Evidence: []Evidence{}, CreatedAt: now, UpdatedAt: now}
	run.AllowedActions = actionsFor(run)
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func (s *Store) Get(id string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	return s.getLocked(id)
}

func (s *Store) Active() (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	id, err := s.activeLocked()
	if err != nil {
		return Run{}, err
	}
	if id == "" {
		return Run{}, ErrNotFound
	}
	return s.getLocked(id)
}

func (s *Store) Record(id string, input RecordInput) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if !containsAction(run.AllowedActions, input.Action) {
		return Run{}, fmt.Errorf("%w: expected one of %v", ErrInvalidTransition, run.AllowedActions)
	}
	if run.Status == StatusBlocked && input.Action == ActionResolveBlock {
		if strings.TrimSpace(input.Kind) == "" || strings.TrimSpace(input.Summary) == "" {
			return Run{}, fmt.Errorf("evidence kind and summary are required")
		}
		run.Evidence = append(run.Evidence, evidenceFromInput(run.Phase, input.Action, input))
		run.Status = StatusActive
		run.UpdatedAt = time.Now().UTC()
		run.AllowedActions = actionsFor(run)
		if err := s.writeLocked(run); err != nil {
			return Run{}, err
		}
		return run, nil
	}
	if run.Status != StatusActive {
		return Run{}, fmt.Errorf("%w: run is %s", ErrInvalidTransition, run.Status)
	}
	next, ok := nextPhase(input.Action)
	if !ok {
		return Run{}, fmt.Errorf("%w: %s does not record a phase", ErrInvalidTransition, input.Action)
	}
	if strings.TrimSpace(input.Kind) == "" || strings.TrimSpace(input.Summary) == "" {
		return Run{}, fmt.Errorf("evidence kind and summary are required")
	}
	if checkpointPhase(run.Phase) {
		if err := authorizeCheckpointProgress(run, input); err != nil {
			return Run{}, err
		}
	}
	run.Evidence = append(run.Evidence, evidenceFromInput(run.Phase, input.Action, input))
	run.Phase = next
	if next == PhaseCompleted {
		run.Status = StatusCompleted
	}
	run.UpdatedAt = time.Now().UTC()
	run.AllowedActions = actionsFor(run)
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

// BeginCheckpointPlan creates the authoritative operational plan or returns
// the same plan after a process restart. A caller may never replace a plan
// with different phase, target, target set, or paths.
func (s *Store) Confirm(id string, action Action) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.Status != StatusActive || (action != ActionConfirmCoreUpgrade && action != ActionConfirmRestore) {
		return Run{}, fmt.Errorf("%w: confirmation %s", ErrInvalidTransition, action)
	}
	if action == ActionConfirmCoreUpgrade && run.Phase != PhaseCoreLoop {
		return Run{}, fmt.Errorf("%w: core upgrade requires %s", ErrInvalidTransition, PhaseCoreLoop)
	}
	run.Confirmations = appendUniqueAction(run.Confirmations, action)
	run.Evidence = append(run.Evidence, Evidence{Phase: run.Phase, Action: action, Kind: "confirmation", Summary: string(action), RecordedAt: time.Now().UTC()})
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func (s *Store) Block(id, reason, target string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.Status != StatusActive || strings.TrimSpace(reason) == "" {
		return Run{}, fmt.Errorf("%w: block requires an active run and reason", ErrInvalidTransition)
	}
	run.Status = StatusBlocked
	run.PendingHuman = append(run.PendingHuman, PendingHuman{Reason: sanitizeSummary(reason), Target: sanitizeSummary(target), CreatedAt: time.Now().UTC()})
	run.UpdatedAt = time.Now().UTC()
	run.AllowedActions = actionsFor(run)
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func (s *Store) ResolveBlock(id string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.Status != StatusBlocked {
		return Run{}, fmt.Errorf("%w: run is not blocked", ErrInvalidTransition)
	}
	run.Status = StatusActive
	run.UpdatedAt = time.Now().UTC()
	run.AllowedActions = actionsFor(run)
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func (s *Store) Abandon(id, reason string) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if (run.Status != StatusActive && run.Status != StatusBlocked) || strings.TrimSpace(reason) == "" {
		return Run{}, fmt.Errorf("%w: abandon requires a non-terminal run and reason", ErrInvalidTransition)
	}
	run.Status = StatusAbandoned
	run.Evidence = append(run.Evidence, Evidence{Phase: run.Phase, Action: "abandon", Kind: "abandon", Summary: sanitizeSummary(reason), RecordedAt: time.Now().UTC()})
	run.UpdatedAt = time.Now().UTC()
	run.AllowedActions = nil
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

// ValidateMutation proves a run belongs to the given canonical root and is
// currently permitted to execute tool. It is deliberately read-only.
func (s *Store) ValidateMutation(id, root, tool string) (Run, error) {
	run, err := s.Get(id)
	if err != nil {
		return Run{}, err
	}
	if run.Root != root {
		return Run{}, ErrRootMismatch
	}
	if run.Status != StatusActive {
		return Run{}, fmt.Errorf("%w: run is %s", ErrMutationNotAllowed, run.Status)
	}
	if tool != "restore_recover" && backup.HasIncompleteRestore(s.root) {
		return Run{}, fmt.Errorf("%w: an incomplete restore journal requires explicit recovery", ErrMutationNotAllowed)
	}
	if !toolAllowed(run, tool) {
		return Run{}, fmt.Errorf("%w: %s is not allowed in %s; allowed actions are %v", ErrMutationNotAllowed, tool, run.Phase, run.AllowedActions)
	}
	return run, nil
}

func (s *Store) getLocked(id string) (Run, error) {
	if id == "" {
		return Run{}, ErrNotFound
	}
	data, err := os.ReadFile(s.path(id))
	if os.IsNotExist(err) {
		return Run{}, ErrNotFound
	}
	if err != nil {
		return Run{}, fmt.Errorf("read run: %w", err)
	}
	var run Run
	if err := json.Unmarshal(data, &run); err != nil {
		return Run{}, fmt.Errorf("decode run: %w", err)
	}
	if run.Version != schemaVersion || run.ID != id || run.Root != s.root {
		return Run{}, fmt.Errorf("invalid or incompatible run record")
	}
	return run, nil
}

func (s *Store) activeLocked() (string, error) {
	entries, err := os.ReadDir(s.dir())
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("list runs: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		run, err := s.getLocked(id)
		if err != nil {
			return "", err
		}
		if run.Status == StatusActive || run.Status == StatusBlocked {
			return id, nil
		}
	}
	return "", nil
}

func (s *Store) ensureDir() error { return os.MkdirAll(s.dir(), 0o700) }

func (s *Store) writeLocked(run Run) error {
	if err := s.ensureDir(); err != nil {
		return err
	}
	data, err := json.Marshal(run)
	if err != nil {
		return fmt.Errorf("encode run: %w", err)
	}
	return atomicfile.WithLock(filepath.Join(s.dir(), ".lock"), func() error {
		if err := atomicfile.WriteFile(s.path(run.ID), data, 0o600); err != nil {
			return fmt.Errorf("replace run: %w", err)
		}
		return nil
	})
}

func (s *Store) SortedRunIDs() ([]string, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	entries, err := os.ReadDir(s.dir())
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".json") {
			ids = append(ids, strings.TrimSuffix(entry.Name(), ".json"))
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// InventoryReport is the durable report input. It refuses partial state so a
// caller cannot manufacture a before/after report from a later filesystem scan.
