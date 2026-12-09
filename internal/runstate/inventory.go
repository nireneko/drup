package runstate

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/nireneko/drup/internal/backup"
	"github.com/nireneko/drup/internal/inventory"
)

type InventoryReport struct {
	Baseline inventory.Inventory `json:"baseline"`
	Final    inventory.Inventory `json:"final"`
	Delta    []inventory.Change  `json:"delta"`
}

func (s *Store) RecordInventoryBaseline(id string, snapshot inventory.Inventory) (Run, error) {
	return s.recordInventory(id, snapshot, true)
}
func (s *Store) RecordInventoryFinal(id string, snapshot inventory.Inventory) (Run, error) {
	return s.recordInventory(id, snapshot, false)
}

// RecordContribPlan atomically replaces the plan evidence for the current
// immediate-major cycle. It does not advance a run: callers must still use
// the existing phase actions to authorize mutations.
func (s *Store) RecordContribPlan(id string, plan json.RawMessage) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	if len(plan) == 0 || !json.Valid(plan) {
		return Run{}, fmt.Errorf("invalid contrib plan")
	}
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if run.Status != StatusActive {
		return Run{}, fmt.Errorf("%w: contrib plan is not allowed in %s", ErrInvalidTransition, run.Phase)
	}
	if backup.HasIncompleteRestore(s.root) {
		return Run{}, fmt.Errorf("%w: an incomplete restore journal requires explicit recovery", ErrMutationNotAllowed)
	}
	run.ContribPlan = append(json.RawMessage(nil), plan...)
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func (s *Store) recordInventory(id string, snapshot inventory.Inventory, baseline bool) (Run, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	if err := validInventory(snapshot); err != nil {
		return Run{}, err
	}
	run, err := s.getLocked(id)
	if err != nil {
		return Run{}, err
	}
	if err := inventoryRecordingAllowed(run, baseline); err != nil {
		return Run{}, err
	}
	if backup.HasIncompleteRestore(s.root) {
		return Run{}, fmt.Errorf("%w: an incomplete restore journal requires explicit recovery", ErrMutationNotAllowed)
	}
	copy := snapshot
	if baseline {
		if run.InventoryBaseline != nil {
			return Run{}, fmt.Errorf("%w: baseline already recorded", ErrInvalidTransition)
		}
		run.InventoryBaseline = &copy
	} else {
		if run.InventoryFinal != nil {
			if reflect.DeepEqual(*run.InventoryFinal, snapshot) {
				return run, nil
			}
			return Run{}, fmt.Errorf("%w: final inventory already recorded", ErrInvalidTransition)
		}
		run.InventoryFinal = &copy
	}
	run.UpdatedAt = time.Now().UTC()
	if err := s.writeLocked(run); err != nil {
		return Run{}, err
	}
	return run, nil
}

func inventoryRecordingAllowed(run Run, baseline bool) error {
	if run.Status != StatusActive {
		return fmt.Errorf("%w: run is %s", ErrInvalidTransition, run.Status)
	}
	if baseline {
		if run.Phase != PhaseBaseline || !containsAction(run.AllowedActions, ActionRecordBaseline) {
			return fmt.Errorf("%w: baseline inventory is not authorized in %s", ErrInvalidTransition, run.Phase)
		}
		return nil
	}
	if run.Phase != PhaseReport || !containsAction(run.AllowedActions, ActionRecordReport) {
		return fmt.Errorf("%w: final inventory is not authorized in %s", ErrInvalidTransition, run.Phase)
	}
	return nil
}
func validInventory(snapshot inventory.Inventory) error {
	if snapshot.SchemaVersion != inventory.SchemaVersion || strings.TrimSpace(snapshot.Core.Version) == "" || strings.TrimSpace(snapshot.Core.Source) == "" {
		return fmt.Errorf("%w: schema version, core version and provenance are required", ErrInventoryIncomplete)
	}
	return nil
}
func (s *Store) InventoryReport(id string) (InventoryReport, error) {
	storeMu.Lock()
	defer storeMu.Unlock()
	run, err := s.getLocked(id)
	if err != nil {
		return InventoryReport{}, err
	}
	if run.InventoryBaseline == nil || run.InventoryFinal == nil {
		return InventoryReport{}, ErrInventoryIncomplete
	}
	if err := validInventory(*run.InventoryBaseline); err != nil {
		return InventoryReport{}, err
	}
	if err := validInventory(*run.InventoryFinal); err != nil {
		return InventoryReport{}, err
	}
	return InventoryReport{Baseline: *run.InventoryBaseline, Final: *run.InventoryFinal, Delta: inventory.Delta(*run.InventoryBaseline, *run.InventoryFinal)}, nil
}
