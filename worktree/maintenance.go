package worktree

import (
	"context"
	"fmt"
	"path/filepath"
)

// StructuralCondition captures the reviewed state before repository-wide repair.
type StructuralCondition struct {
	Path, GitDir, DotGitTarget, Generation string
	Exists                                 bool
}
type MaintenanceRequest struct {
	Expected      []StructuralCondition
	Repair, Prune bool
}

func (r *Repository) Maintain(ctx context.Context, req MaintenanceRequest) (inventory Inventory, err error) {
	err = r.WithLock(ctx, func(s *Scope) error { inventory, err = s.Maintain(ctx, req); return err })
	return inventory, err
}

// Maintain repairs backlinks before pruning. Repair refuses to run when it would
// affect a registration outside the caller's reviewed snapshot, and pruning
// removes only the reviewed registrations that Git reports as prunable.
func (s *Scope) Maintain(ctx context.Context, req MaintenanceRequest) (Inventory, error) {
	if err := s.check(ctx); err != nil {
		return Inventory{}, err
	}
	if err := s.rejectCreation(); err != nil {
		return Inventory{}, err
	}
	current, err := s.inspectForMaintenance(ctx)
	if err != nil {
		return current, err
	}
	if req.Repair || req.Prune {
		op := "repository-wide metadata pruning"
		if req.Repair {
			op = "repository-wide repair"
		}
		if err := rejectUnreadableForMaintenance(current.Entries, op); err != nil {
			return current, err
		}
	}
	if err := validateStructuralConditions(current.Entries, req.Expected); err != nil {
		return current, err
	}
	if req.Repair {
		if err := validateRepairScope(current.Entries, req.Expected); err != nil {
			return current, err
		}
		if _, err := s.repo.run(ctx, s.repo.path, "worktree", "repair"); err != nil {
			return current, fmt.Errorf("repair worktree backlinks: %w", err)
		}
		current, err = s.inspectForMaintenance(ctx)
		if err != nil {
			return current, err
		}
	}
	if req.Prune {
		reviewed := make(map[string]bool, len(req.Expected))
		for _, condition := range req.Expected {
			reviewed[comparableWorktreePath(condition.Path)] = !condition.Exists
		}
		// Native pruning would remove every missing record, reviewed or not.
		for _, entry := range current.Entries {
			if !entry.Prunable || !reviewed[comparableWorktreePath(entry.Path)] {
				continue
			}
			if _, err := s.PruneRegistration(ctx, entry.Path); err != nil {
				return current, fmt.Errorf("prune missing worktree %s: %w", entry.Path, err)
			}
		}
	}
	return s.inspectForMaintenance(ctx)
}

// inspectForMaintenance accepts a worktree with an unusable .git, so that it does
// not stop the pruning of others. validateRepairScope refuses to repair it.
func (s *Scope) inspectForMaintenance(ctx context.Context) (Inventory, error) {
	inventory, err := s.Inspect(ctx)
	if IsIncompleteInventory(err) {
		err = nil
	}
	return inventory, err
}

func rejectUnreadableForMaintenance(current []Entry, op string) error {
	for _, inspection := range current {
		if inspection.Unreadable {
			return fmt.Errorf(
				"unreadable worktree %s prevents %s: %s",
				inspection.Path,
				op,
				inspection.UnreadableReason,
			)
		}
	}
	return nil
}

func validateRepairScope(
	current []Entry,
	expected []StructuralCondition,
) error {
	expectedRepair := make(map[string]bool, len(expected))
	for _, condition := range expected {
		if condition.Exists &&
			comparableWorktreePath(condition.DotGitTarget) !=
				comparableWorktreePath(condition.GitDir) {
			expectedRepair[comparableWorktreePath(condition.Path)] = true
		}
	}
	for _, inspection := range current {
		if inspection.Exists &&
			comparableWorktreePath(inspection.DotGitTarget) !=
				comparableWorktreePath(inspection.GitDir) &&
			!expectedRepair[comparableWorktreePath(inspection.Path)] {
			return fmt.Errorf(
				"unexpected repairable worktree %s prevents repository-wide repair",
				inspection.Path,
			)
		}
	}
	return nil
}

func validateStructuralConditions(
	current []Entry,
	expected []StructuralCondition,
) error {
	byPath := make(map[string]Entry, len(current))
	for _, inspection := range current {
		byPath[comparableWorktreePath(inspection.Path)] = inspection
	}
	for _, condition := range expected {
		inspection, ok := byPath[comparableWorktreePath(condition.Path)]
		if !ok ||
			inspection.Unreadable ||
			pathKey(inspection.GitDir) != pathKey(condition.GitDir) ||
			filepath.Clean(inspection.DotGitTarget) != filepath.Clean(condition.DotGitTarget) ||
			inspection.Generation != condition.Generation ||
			inspection.Exists != condition.Exists {
			return fmt.Errorf(
				"worktree structural state changed for %s",
				condition.Path,
			)
		}
	}
	return nil
}
