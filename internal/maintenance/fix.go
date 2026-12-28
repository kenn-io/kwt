package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"go.kenn.io/kwt/internal/config"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// RegistryMutator is the narrow registry surface needed after Git maintenance
// releases its repository lock.
type RegistryMutator interface {
	UnregisterIfGeneration(string, string) (bool, error)
	CompareAndSwap(string, *registry.WorktreeEntry, *registry.WorktreeEntry) (bool, error)
	CompareAndSwapAliases([]*registry.WorktreeEntry, *registry.WorktreeEntry) (bool, error)
	AcquireCreation(string) (func() error, bool, error)
}

// ProjectMutator is the narrow configuration surface used after Git and
// registry maintenance have released their locks.
type ProjectMutator interface {
	RemoveProject(context.Context, config.ProjectRegistration) (bool, error)
	RelocateProject(context.Context, config.ProjectRegistration, models.Project) (bool, error)
}

// Fixer applies only findings whose inspection established unique ownership.
type Fixer struct {
	Registry           RegistryMutator
	RegistryEntries    []*registry.WorktreeEntry
	MaintainRepository func(context.Context, string, shared.MaintenanceRequest) (shared.Inventory, error)
	PathExists         func(string) (bool, error)
	Projects           ProjectMutator
	InspectRepository  func(string) (RepositorySnapshot, error)
	WithIdentity       func(context.Context, string, string, func(*shared.Scope) error) error
}

// Fix repairs backlinks before native metadata pruning per repository, then
// conditionally removes unchanged stale registry entries after Git unlocks.
func (f *Fixer) Fix(ctx context.Context, report Report) error {
	f.setDefaults()
	entries := make(map[string]*registry.WorktreeEntry, len(f.RegistryEntries))
	for _, entry := range f.RegistryEntries {
		if entry == nil {
			continue
		}
		entries[pathKey(entry.Path)] = entry
	}
	for _, repositoryReport := range report.Repositories {
		if err := ctx.Err(); err != nil {
			return err
		}
		blocked := make(map[string]bool)
		structural := make(map[string]FindingCode)
		var repairBacklinks bool
		var repairBacklinksBlocked bool
		var pruneMissing bool
		replaced := make(map[string]bool)
		brokenLinks := make(map[string]bool)
		for _, finding := range repositoryReport.Findings {
			key := pathKey(finding.Path)
			repairBacklinksBlocked = repairBacklinksBlocked || blocksRepair(finding)
			switch finding.Code {
			case ReplacedWorktreeRegistration:
				if finding.Fixable {
					replaced[key] = true
				}
			case AmbiguousWorktreeBacklink:
				blocked[key] = true
			case RepositoryIdentityMismatch:
				blocked[key] = true
			case BrokenWorktreeBacklink:
				brokenLinks[key] = true
				if finding.Fixable {
					repairBacklinks = true
					structural[key] = finding.Code
				}
			case MissingWorktreeDirectory:
				if finding.Fixable {
					pruneMissing = true
					structural[key] = finding.Code
				}
			}
		}
		// Git's repair rewrites the .git file at every recorded path, so another
		// repository's checkout must lose its stale record before repair runs.
		for _, inspection := range repositoryReport.Worktrees {
			if inspection.StaleGitDir == "" || !replaced[pathKey(inspection.Path)] {
				continue
			}
			pruned, err := pruneReplacedRegistration(ctx, repositoryReport.Root, inspection)
			if err != nil {
				return fmt.Errorf("remove replaced worktree registration for %s: %w", inspection.Path, err)
			}
			if !pruned {
				repairBacklinksBlocked = true
			}
		}
		if repairBacklinksBlocked {
			repairBacklinks = false
			for path, code := range structural {
				if code == BrokenWorktreeBacklink {
					delete(structural, path)
				}
			}
		}
		if repairBacklinks || pruneMissing {
			request := shared.MaintenanceRequest{
				Repair: repairBacklinks,
				Prune:  pruneMissing,
			}
			for _, inspection := range repositoryReport.Worktrees {
				if _, ok := structural[pathKey(inspection.Path)]; !ok {
					continue
				}
				request.Expected = append(request.Expected, shared.StructuralCondition{
					Path:         inspection.Path,
					GitDir:       inspection.GitDir,
					DotGitTarget: inspection.DotGitTarget,
					Generation:   inspection.Generation,
					Exists:       inspection.Exists,
				})
			}
			inventory, err := f.MaintainRepository(ctx, repositoryReport.Root, request)
			if err != nil {
				return fmt.Errorf("maintain worktrees for %s: %w", repositoryReport.Root, err)
			}
			for _, entry := range inventory.Entries {
				if !entry.Exists {
					// The registry record stays with a Git record that was kept.
					blocked[pathKey(entry.Path)] = true
				}
			}
		}

		for _, finding := range repositoryReport.Findings {
			condition := finding.RegistryAliasRepair
			if finding.Code != DuplicateRegistryEntry || !finding.Fixable ||
				condition == nil || f.Registry == nil {
				continue
			}
			if condition.Retained == nil {
				confirmedAbsent := true
				for _, entry := range condition.Expected {
					// These records also stay with a Git record that was kept.
					if entry == nil || blocked[pathKey(entry.Path)] {
						confirmedAbsent = false
						break
					}
					exists, err := f.PathExists(entry.Path)
					if err != nil {
						return fmt.Errorf(
							"recheck stale registry alias path %s: %w",
							entry.Path,
							err,
						)
					}
					if exists {
						confirmedAbsent = false
						break
					}
				}
				if !confirmedAbsent {
					continue
				}
			}
			if _, err := f.Registry.CompareAndSwapAliases(
				condition.Expected,
				condition.Retained,
			); err != nil {
				return fmt.Errorf(
					"collapse duplicate registry aliases for %s: %w",
					finding.Path,
					err,
				)
			}
		}

		inspections := make(map[string]shared.Entry, len(repositoryReport.Worktrees))
		for _, inspection := range repositoryReport.Worktrees {
			inspections[pathKey(inspection.Path)] = inspection
		}
		for _, finding := range repositoryReport.Findings {
			key := pathKey(finding.Path)
			if finding.Code != RegistryGenerationMismatch || !finding.Fixable || blocked[key] {
				continue
			}
			if repairBacklinksBlocked && brokenLinks[key] {
				// Git cannot open the checkout until its link is repaired.
				continue
			}
			entry := entries[key]
			inspection, ok := inspections[key]
			if entry == nil || !ok || f.Registry == nil ||
				inspection.GenerationStatus != shared.GenerationValid {
				continue
			}
			if err := f.withInactiveCreation(entry, func() error {
				err := f.WithIdentity(ctx, entry.Path, inspection.Generation, func(scope *shared.Scope) error {
					exists, err := f.PathExists(entry.Path)
					if err != nil {
						return fmt.Errorf("recheck registry generation path %s: %w", entry.Path, err)
					}
					if !exists {
						return nil
					}
					replacement := *entry
					replacement.Generation = inspection.Generation
					replacement.CreationToken = ""
					replacement.ExpiresAt = nil
					if entry.Generation != "" {
						current, err := scope.Inspect(ctx)
						if err != nil && !shared.IsIncompleteInventory(err) {
							return fmt.Errorf("recheck replaced worktree %s: %w", entry.Path, err)
						}
						live, gone := worktreeAfter(current.Entries, entry.Path, entry.Generation)
						if !gone {
							return nil
						}
						replacement.Branch = live.Branch
						replacement.Hash = ""
						replacement.IsMain = false
						replacement.RegisteredAt = time.Time{}
						// exec --on accepts a complete record as proof of review, and
						// nobody has opened this worktree under the record yet.
						replacement.UnreviewedRemoteSource = true
					}
					if _, err := f.Registry.CompareAndSwap(entry.Path, entry, &replacement); err != nil {
						return fmt.Errorf("reconcile registry generation for %s: %w", entry.Path, err)
					}
					return nil
				})
				var conditionErr *shared.ConditionError
				if errors.As(err, &conditionErr) && conditionErr.Reason == shared.ReasonGenerationChanged {
					return nil
				}
				return err
			}); err != nil {
				return err
			}
		}

		for _, finding := range repositoryReport.Findings {
			if finding.Code != StaleRegistryEntry || !finding.Fixable ||
				blocked[pathKey(finding.Path)] {
				continue
			}
			entry := entries[pathKey(finding.Path)]
			if entry == nil || f.Registry == nil {
				continue
			}
			if err := f.withInactiveCreation(entry, func() error {
				exists, err := f.PathExists(entry.Path)
				if err != nil {
					return fmt.Errorf("recheck stale registry path %s: %w", entry.Path, err)
				}
				if exists {
					return nil
				}
				if entry.CreationToken == "" && shared.ValidateWorktreeGeneration(entry.Generation) == nil {
					if _, err := f.Registry.UnregisterIfGeneration(entry.Path, entry.Generation); err != nil {
						return fmt.Errorf("unregister stale worktree %s: %w", entry.Path, err)
					}
					return nil
				}
				if _, err := f.Registry.CompareAndSwap(entry.Path, entry, nil); err != nil {
					return fmt.Errorf("remove stale legacy registry entry %s: %w", entry.Path, err)
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if f.Projects == nil {
		return nil
	}
	for _, repositoryReport := range report.Repositories {
		for _, finding := range repositoryReport.Findings {
			if _, err := f.FixProject(ctx, finding); err != nil {
				return err
			}
		}
	}
	return nil
}

// blocksRepair reports whether the finding rules out Git's repair. That command
// rewrites every link in the repository that does not name its own record.
func blocksRepair(finding Finding) bool {
	switch finding.Code {
	case AmbiguousWorktreeBacklink:
		return true
	case BrokenWorktreeBacklink, ReplacedWorktreeRegistration:
		return !finding.Fixable
	}
	return false
}

// pruneReplacedRegistration removes the reviewed stale record unless it changed,
// Git is using it, or it holds unsaved work.
func pruneReplacedRegistration(ctx context.Context, root string, reviewed shared.Entry) (pruned bool, err error) {
	repo, err := gitadapter.NewWithContext(ctx, root).WorktreeRepository(ctx, nil)
	if err != nil {
		return false, err
	}
	err = repo.PruneReplaced(ctx, reviewed, func(prune func() error) error {
		unlock, locked, err := lockRecord(reviewed.StaleGitDir)
		if err != nil || !locked {
			return err
		}
		unsaved, err := unsavedRegistrationState(ctx, root, reviewed.StaleGitDir)
		if err != nil || unsaved != "" {
			return errors.Join(err, unlock())
		}
		if err := prune(); err != nil {
			return errors.Join(err, unlock())
		}
		// The locks went with the record. Git can already have reused its name.
		pruned = true
		return nil
	})
	return pruned, err
}

var recordLocks = []string{"index.lock", "HEAD.lock"}

// lockRecord takes the locks Git takes before it changes a worktree's index or
// HEAD. The repository lock does not cover native Git, so without these a moved
// worktree could stage work after the check and lose it to the deletion. It
// reports false when Git already holds one, or when these locks do not work.
func lockRecord(gitDir string) (unlock func() error, locked bool, err error) {
	if usesReftable(gitDir) {
		return nil, false, nil
	}
	var held []string
	unlock = func() error {
		var errs []error
		for _, path := range held {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	for _, name := range recordLocks {
		path := filepath.Join(gitDir, name)
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			return nil, false, unlock()
		}
		if err != nil {
			return nil, false, errors.Join(fmt.Errorf("lock worktree record: %w", err), unlock())
		}
		held = append(held, path)
		// Windows cannot delete the record while the file is open.
		if err := file.Close(); err != nil {
			return nil, false, errors.Join(fmt.Errorf("lock worktree record: %w", err), unlock())
		}
	}
	return unlock, true, nil
}

// usesReftable reports whether Git keeps the record's HEAD in the reftable
// format, where a change of HEAD does not take HEAD.lock.
func usesReftable(gitDir string) bool {
	_, err := os.Lstat(filepath.Join(gitDir, "reftable"))
	return !errors.Is(err, os.ErrNotExist)
}

// FixProject rechecks one project finding and reports whether its guarded
// registration replacement or removal actually changed the persisted entry.
func (f *Fixer) FixProject(ctx context.Context, finding Finding) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	condition := finding.ProjectRepair
	if f.Projects == nil || !finding.Fixable || condition == nil {
		return false, nil
	}
	f.setDefaults()
	exists, err := f.PathExists(finding.Path)
	if err != nil {
		return false, fmt.Errorf("recheck configured project path %s: %w", finding.Path, err)
	}
	if exists {
		return false, nil
	}

	switch condition.Action {
	case RemoveProject:
		changed, err := f.Projects.RemoveProject(ctx, condition.Expected)
		if err != nil {
			return false, fmt.Errorf("remove stale project registration %s: %w", finding.Path, err)
		}
		return changed, nil
	case RelocateProject:
		var (
			target RepositorySnapshot
			err    error
		)
		if f.InspectRepository != nil {
			target, err = f.InspectRepository(condition.TargetRoot)
		} else {
			inspector := &Inspector{Config: &models.Config{}}
			inspector.setDefaults()
			target, err = inspector.inspectRepositoryContext(ctx, condition.TargetRoot, nil)
		}
		if err != nil {
			return false, fmt.Errorf("recheck project relocation target %s: %w", condition.TargetRoot, err)
		}
		targetIdentity, identityOK := repairableProjectIdentity(target.RepositoryIdentity)
		// projects recover may choose a repository without a remote. Its
		// identity is its path, so only the exact value matches.
		if !identityOK && target.RepositoryIdentity == condition.TargetRepository {
			targetIdentity, identityOK = target.RepositoryIdentity, target.RepositoryIdentity != ""
		}
		if pathKey(target.Root) != pathKey(condition.TargetRoot) ||
			pathKey(target.CommonDir) != pathKey(condition.TargetCommonDir) ||
			!identityOK || !repositoryIdentityMatchesAny(targetIdentity, condition.TargetRepository) {
			return false, nil
		}
		replacement := condition.Expected.Persisted
		replacement.Path = condition.TargetRoot
		replacement.Repository = condition.TargetRepository
		changed, err := f.Projects.RelocateProject(ctx, condition.Expected, replacement)
		if err != nil {
			return false, fmt.Errorf("relocate project registration %s: %w", finding.Path, err)
		}
		return changed, nil
	}
	return false, nil
}

func (f *Fixer) withInactiveCreation(
	entry *registry.WorktreeEntry,
	change func() error,
) error {
	if entry.CreationToken == "" {
		return change()
	}
	release, acquired, err := f.Registry.AcquireCreation(entry.Path)
	if err != nil {
		return fmt.Errorf("inspect registry creation ownership for %s: %w", entry.Path, err)
	}
	if !acquired {
		return nil
	}
	changeErr := change()
	releaseErr := release()
	if releaseErr != nil {
		releaseErr = fmt.Errorf(
			"release registry creation ownership for %s: %w",
			entry.Path,
			releaseErr,
		)
	}
	return errors.Join(changeErr, releaseErr)
}

func (f *Fixer) setDefaults() {
	if f.MaintainRepository == nil {
		f.MaintainRepository = func(
			ctx context.Context, root string,
			request shared.MaintenanceRequest,
		) (shared.Inventory, error) {
			repo, err := gitadapter.New(root).WorktreeRepository(ctx, nil)
			if err != nil {
				return shared.Inventory{}, err
			}
			var inventory shared.Inventory
			err = repo.WithLock(ctx, func(scope *shared.Scope) error {
				// The record may have gained work since it was inspected.
				request.Expected = slices.DeleteFunc(request.Expected, func(condition shared.StructuralCondition) bool {
					if condition.Exists {
						return false
					}
					unsaved, err := unsavedRegistrationState(ctx, root, condition.GitDir)
					return err != nil || unsaved != ""
				})
				inventory, err = scope.Maintain(ctx, request)
				return err
			})
			return inventory, err
		}
	}
	if f.PathExists == nil {
		f.PathExists = pathExists
	}
	if f.WithIdentity == nil {
		f.WithIdentity = func(ctx context.Context, path, expected string, operation func(*shared.Scope) error) error {
			repo, err := gitadapter.New(path).WorktreeRepository(ctx, nil)
			if err != nil {
				return err
			}
			return repo.WithIdentity(ctx, path, shared.IdentityPolicy{FileName: "kwt-generation", Value: expected}, operation)
		}
	}
}
