package maintenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	gitadapter "go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func TestFixerRepairsBeforePruningAndRegistryCleanup(t *testing.T) {
	generation := "0123456789abcdef0123456789abcdef"
	entry := &registry.WorktreeEntry{
		Path: "/worktrees/missing", Repository: "github.com/acme/widget",
		Generation: generation,
	}
	var calls []string
	store := &fakeRegistryMutator{
		unregister: func(path, gotGeneration string) (bool, error) {
			calls = append(calls, "unregister")
			assert.Equal(t, entry.Path, path)
			assert.Equal(t, generation, gotGeneration)
			return true, nil
		},
	}
	fixer := &Fixer{
		Registry:        store,
		RegistryEntries: []*registry.WorktreeEntry{entry},
		MaintainRepository: func(_ context.Context, root string, request shared.MaintenanceRequest) (shared.Inventory, error) {
			calls = append(calls, "maintain")
			assert.Equal(t, "/repos/widget", root)
			assert.True(t, request.Repair)
			assert.True(t, request.Prune)
			require.Len(t, request.Expected, 2)
			return shared.Inventory{}, nil
		},
		PathExists: func(string) (bool, error) { return false, nil },
	}
	report := Report{Repositories: []RepositoryReport{{
		Root: "/repos/widget",
		Worktrees: []shared.Entry{
			{Path: "/worktrees/broken", GitDir: "/repos/widget/.git/worktrees/broken", DotGitTarget: "/old/widget/.git/worktrees/broken", Exists: true},
			{Path: "/worktrees/missing", GitDir: "/repos/widget/.git/worktrees/missing", Generation: generation, Exists: false},
		},
		Findings: []Finding{
			{Code: BrokenWorktreeBacklink, Path: "/worktrees/broken", Fixable: true},
			{Code: MissingWorktreeDirectory, Path: "/worktrees/missing", Fixable: true},
			{Code: StaleRegistryEntry, Path: "/worktrees/missing", Fixable: true},
		},
	}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Equal(t, []string{"maintain", "unregister"}, calls)
}

func TestFixerSkipsRepositoryPruneWhenAnyMissingRecordIsNotFixable(t *testing.T) {
	var mutationCalls int
	fixer := &Fixer{
		MaintainRepository: func(context.Context, string, shared.MaintenanceRequest) (shared.Inventory, error) {
			mutationCalls++
			return shared.Inventory{}, nil
		},
	}
	report := Report{Repositories: []RepositoryReport{{
		Root: "/repos/widget",
		Worktrees: []shared.Entry{
			{Path: "/worktrees/fixable", Exists: false, Prunable: true},
			{Path: "/worktrees/ambiguous", Exists: false, Prunable: true},
		},
		Findings: []Finding{
			{Code: MissingWorktreeDirectory, Path: "/worktrees/fixable", Fixable: true},
			{Code: AmbiguousWorktreeBacklink, Path: "/worktrees/ambiguous", Fixable: false},
			{Code: MissingWorktreeDirectory, Path: "/worktrees/ambiguous", Fixable: false},
		},
	}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Zero(t, mutationCalls)
}

func TestFixerSkipsBacklinkRepairButContinuesOtherSafeCleanup(t *testing.T) {
	generation := "0123456789abcdef0123456789abcdef"
	entry := &registry.WorktreeEntry{
		Path: "/worktrees/stale", Generation: generation,
	}
	var calls []string
	fixer := &Fixer{
		Registry:        &fakeRegistryMutator{unregister: func(string, string) (bool, error) { calls = append(calls, "unregister"); return true, nil }},
		RegistryEntries: []*registry.WorktreeEntry{entry},
		MaintainRepository: func(_ context.Context, _ string, request shared.MaintenanceRequest) (shared.Inventory, error) {
			if request.Repair {
				return shared.Inventory{}, errors.New("unexpected partial backlink repair")
			}
			calls = append(calls, "prune")
			require.True(t, request.Prune)
			require.Len(t, request.Expected, 1)
			assert.Equal(t, "/worktrees/missing", request.Expected[0].Path)
			return shared.Inventory{}, nil
		},
		PathExists: func(string) (bool, error) { return false, nil },
	}
	report := Report{Repositories: []RepositoryReport{{
		Root: "/repos/widget",
		Worktrees: []shared.Entry{
			{Path: "/worktrees/fixable-backlink", Exists: true},
			{Path: "/worktrees/ambiguous-backlink", Exists: true},
			{Path: "/worktrees/missing", Generation: generation, Exists: false},
		},
		Findings: []Finding{
			{Code: BrokenWorktreeBacklink, Path: "/worktrees/fixable-backlink", Fixable: true},
			{Code: AmbiguousWorktreeBacklink, Path: "/worktrees/ambiguous-backlink", Fixable: false},
			{Code: MissingWorktreeDirectory, Path: "/worktrees/missing", Fixable: true},
			{Code: StaleRegistryEntry, Path: entry.Path, Fixable: true},
		},
	}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Equal(t, []string{"prune", "unregister"}, calls)
}

func TestFixerDeletesGenerationlessStaleRegistryEntryByFullEntryCAS(t *testing.T) {
	observed := &registry.WorktreeEntry{
		Path: "/worktrees/legacy", Repository: "github.com/acme/widget", Branch: "legacy",
	}
	report := Report{Repositories: []RepositoryReport{{Findings: []Finding{{
		Code: StaleRegistryEntry, Path: observed.Path, Fixable: true,
	}}}}}

	t.Run("unchanged entry", func(t *testing.T) {
		var removed bool
		fixer := &Fixer{
			Registry: &fakeRegistryMutator{compareAndSwap: func(path string, expected, replacement *registry.WorktreeEntry) (bool, error) {
				assert.Equal(t, observed.Path, path)
				assert.Equal(t, observed, expected)
				assert.Nil(t, replacement)
				removed = true
				return true, nil
			}},
			RegistryEntries: []*registry.WorktreeEntry{observed},
			PathExists:      func(string) (bool, error) { return false, nil },
		}

		err := fixer.Fix(t.Context(), report)

		require.NoError(t, err)
		assert.True(t, removed)
	})

	t.Run("concurrent replacement", func(t *testing.T) {
		replacement := *observed
		replacement.Branch = "replacement"
		current := &replacement
		fixer := &Fixer{
			Registry: &fakeRegistryMutator{compareAndSwap: func(_ string, expected, _ *registry.WorktreeEntry) (bool, error) {
				assert.Equal(t, observed, expected)
				return false, nil
			}},
			RegistryEntries: []*registry.WorktreeEntry{observed},
			PathExists:      func(string) (bool, error) { return false, nil },
		}

		err := fixer.Fix(t.Context(), report)

		require.NoError(t, err)
		assert.Equal(t, "replacement", current.Branch)
	})

	t.Run("active creation", func(t *testing.T) {
		creating := *observed
		creating.CreationToken = "creation-owner"
		var compared bool
		fixer := &Fixer{
			Registry: &fakeRegistryMutator{
				acquireCreation: func(string) (func() error, bool, error) {
					return nil, false, nil
				},
				compareAndSwap: func(string, *registry.WorktreeEntry, *registry.WorktreeEntry) (bool, error) {
					compared = true
					return true, nil
				},
			},
			RegistryEntries: []*registry.WorktreeEntry{&creating},
			PathExists:      func(string) (bool, error) { return false, nil },
		}

		err := fixer.Fix(t.Context(), report)

		require.NoError(t, err)
		assert.False(t, compared)
	})
}

func TestFixerCleansAbandonedCreationUnderPathLock(t *testing.T) {
	entry := &registry.WorktreeEntry{
		Path: "/worktrees/abandoned", Branch: "topic", CreationToken: "abandoned",
	}
	var calls []string
	store := &fakeRegistryMutator{
		acquireCreation: func(path string) (func() error, bool, error) {
			assert.Equal(t, entry.Path, path)
			calls = append(calls, "lock")
			return func() error { calls = append(calls, "unlock"); return nil }, true, nil
		},
		compareAndSwap: func(path string, expected, replacement *registry.WorktreeEntry) (bool, error) {
			calls = append(calls, "remove")
			assert.Equal(t, entry.Path, path)
			assert.Equal(t, entry, expected)
			assert.Nil(t, replacement)
			return true, nil
		},
	}
	fixer := &Fixer{
		Registry: store, RegistryEntries: []*registry.WorktreeEntry{entry},
		PathExists: func(string) (bool, error) { return false, nil },
	}
	report := Report{Repositories: []RepositoryReport{{Findings: []Finding{{
		Code: StaleRegistryEntry, Path: entry.Path, Fixable: true,
	}}}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Equal(t, []string{"lock", "remove", "unlock"}, calls)
}

func TestFixerReportsChangeAndCreationReleaseErrors(t *testing.T) {
	changeErr := errors.New("registry change failed")
	releaseErr := errors.New("creation lock release failed")
	fixer := &Fixer{Registry: &fakeRegistryMutator{
		acquireCreation: func(string) (func() error, bool, error) {
			return func() error { return releaseErr }, true, nil
		},
	}}

	err := fixer.withInactiveCreation(
		&registry.WorktreeEntry{Path: "/worktrees/abandoned", CreationToken: "owner"},
		func() error { return changeErr },
	)

	require.ErrorIs(t, err, changeErr)
	require.ErrorIs(t, err, releaseErr)
}

func TestFixerPreservesNonemptyRegistryGenerationMismatch(t *testing.T) {
	gitGeneration := "0123456789abcdef0123456789abcdef"
	observed := &registry.WorktreeEntry{
		Path:       "/worktrees/topic",
		Repository: "github.com/acme/widget",
		Branch:     "topic",
		Generation: "fedcba9876543210fedcba9876543210",
	}
	report := Report{Repositories: []RepositoryReport{{
		Worktrees: []shared.Entry{{
			Path:             observed.Path,
			Exists:           true,
			Generation:       gitGeneration,
			GenerationStatus: shared.GenerationValid,
		}},
		Findings: []Finding{{
			Code: RegistryGenerationMismatch, Path: observed.Path, Fixable: true,
		}},
	}}}
	var swapped bool
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{compareAndSwap: func(string, *registry.WorktreeEntry, *registry.WorktreeEntry) (bool, error) {
			swapped = true
			return true, nil
		}},
		RegistryEntries: []*registry.WorktreeEntry{observed},
		PathExists:      func(string) (bool, error) { return true, nil },
		WithIdentity: func(_ context.Context, _ string, _ string, operation func(*shared.Scope) error) error {
			return operation(nil)
		},
	}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.False(t, swapped)
}

func TestFixerCollapsesOnlyCompleteEquivalentRegistryAliasGroup(t *testing.T) {
	const generation = "0123456789abcdef0123456789abcdef"
	worktreePath := t.TempDir()
	aliasPath := filepath.Dir(worktreePath) + string(os.PathSeparator) + "." +
		string(os.PathSeparator) + filepath.Base(worktreePath)
	first := &registry.WorktreeEntry{
		Path: worktreePath, Repository: "github.com/acme/widget",
		Branch: "feature/topic", Generation: generation,
	}
	second := *first
	second.Path = aliasPath
	stale := &registry.WorktreeEntry{
		Path: filepath.Join(t.TempDir(), "stale"), Generation: generation,
	}
	aliasCalls := 0
	staleCalls := 0
	mutator := &fakeRegistryMutator{
		compareAliases: func(
			expected []*registry.WorktreeEntry,
			retained *registry.WorktreeEntry,
		) (bool, error) {
			aliasCalls++
			assert.Equal(t, []*registry.WorktreeEntry{first, &second}, expected)
			assert.Equal(t, first, retained)
			return true, nil
		},
		unregister: func(path, gotGeneration string) (bool, error) {
			staleCalls++
			assert.Equal(t, stale.Path, path)
			assert.Equal(t, stale.Generation, gotGeneration)
			return true, nil
		},
	}
	condition := &RegistryAliasRepairCondition{
		Expected: []*registry.WorktreeEntry{first, &second},
		Retained: first,
	}
	fixer := &Fixer{
		Registry:        mutator,
		RegistryEntries: []*registry.WorktreeEntry{first, &second, stale},
		PathExists: func(path string) (bool, error) {
			return path != stale.Path, nil
		},
	}
	report := Report{Repositories: []RepositoryReport{{Findings: []Finding{
		{
			Code: DuplicateRegistryEntry, Path: first.Path, Fixable: true,
			RegistryAliasRepair: condition,
		},
		{Code: StaleRegistryEntry, Path: stale.Path, Fixable: true},
		{
			Code: DuplicateRegistryEntry, Path: "/manual", Fixable: false,
			RegistryAliasRepair: condition,
		},
	}}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Equal(t, 1, aliasCalls)
	assert.Equal(t, 1, staleCalls)
}

func TestFixerRemovesCompleteMissingRegistryAliasGroup(t *testing.T) {
	realParent := t.TempDir()
	worktreePath := filepath.Join(realParent, "missing-worktree")
	aliasPath := realParent + string(os.PathSeparator) + "." +
		string(os.PathSeparator) + "missing-worktree"
	first := &registry.WorktreeEntry{
		Path: worktreePath, Repository: "github.com/acme/widget",
		Branch: "feature/topic",
	}
	second := *first
	second.Path = aliasPath
	aliasCalls := 0
	singleEntryCalls := 0
	mutator := &fakeRegistryMutator{
		compareAliases: func(
			expected []*registry.WorktreeEntry,
			retained *registry.WorktreeEntry,
		) (bool, error) {
			aliasCalls++
			assert.Equal(t, []*registry.WorktreeEntry{first, &second}, expected)
			assert.Nil(t, retained)
			return true, nil
		},
		compareAndSwap: func(
			string,
			*registry.WorktreeEntry,
			*registry.WorktreeEntry,
		) (bool, error) {
			singleEntryCalls++
			return true, nil
		},
		unregister: func(string, string) (bool, error) {
			singleEntryCalls++
			return true, nil
		},
	}
	condition := &RegistryAliasRepairCondition{
		Expected: []*registry.WorktreeEntry{first, &second},
	}
	fixer := &Fixer{
		Registry:        mutator,
		RegistryEntries: []*registry.WorktreeEntry{first, &second},
	}
	report := Report{Repositories: []RepositoryReport{{Findings: []Finding{{
		Code: DuplicateRegistryEntry, Path: first.Path, Fixable: true,
		RegistryAliasRepair: condition,
	}}}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Equal(t, 1, aliasCalls)
	assert.Zero(t, singleEntryCalls)
}

func TestFixerPreservesMissingRegistryAliasGroupWhenPathReappears(t *testing.T) {
	first := &registry.WorktreeEntry{
		Path: "/worktrees/reused", Repository: "github.com/acme/widget",
		Branch: "feature/topic",
	}
	second := *first
	second.Path = "/worktrees/./reused"
	aliasCalls := 0
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{compareAliases: func(
			[]*registry.WorktreeEntry,
			*registry.WorktreeEntry,
		) (bool, error) {
			aliasCalls++
			return true, nil
		}},
		RegistryEntries: []*registry.WorktreeEntry{first, &second},
		PathExists: func(string) (bool, error) {
			return true, nil
		},
	}
	report := Report{Repositories: []RepositoryReport{{Findings: []Finding{{
		Code: DuplicateRegistryEntry, Path: first.Path, Fixable: true,
		RegistryAliasRepair: &RegistryAliasRepairCondition{
			Expected: []*registry.WorktreeEntry{first, &second},
		},
	}}}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Zero(t, aliasCalls)
}

func TestFixerAdoptsGenerationlessRegistryEntryWithoutExpiration(t *testing.T) {
	gitGeneration := "0123456789abcdef0123456789abcdef"
	expiresAt := time.Now().Add(-time.Hour)
	observed := &registry.WorktreeEntry{
		Path:       "/worktrees/legacy",
		Repository: "github.com/acme/widget",
		Branch:     "legacy",
		Generation: "",
		ExpiresAt:  &expiresAt,
	}
	report := Report{Repositories: []RepositoryReport{{
		Worktrees: []shared.Entry{{
			Path:             observed.Path,
			Exists:           true,
			Generation:       gitGeneration,
			GenerationStatus: shared.GenerationValid,
		}},
		Findings: []Finding{{
			Code: RegistryGenerationMismatch, Path: observed.Path, Fixable: true,
		}},
	}}}
	var swapped bool
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{compareAndSwap: func(path string, expected, replacement *registry.WorktreeEntry) (bool, error) {
			assert.Equal(t, observed.Path, path)
			assert.Equal(t, observed, expected)
			require.NotNil(t, replacement)
			assert.Equal(t, gitGeneration, replacement.Generation)
			assert.Nil(t, replacement.ExpiresAt)
			assert.Equal(t, observed.Branch, replacement.Branch)
			swapped = true
			return true, nil
		}},
		RegistryEntries: []*registry.WorktreeEntry{observed},
		PathExists:      func(string) (bool, error) { return true, nil },
		WithIdentity: func(_ context.Context, _ string, _ string, operation func(*shared.Scope) error) error {
			return operation(nil)
		},
	}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.True(t, swapped)
}

func TestFixerDoesNotAdoptGenerationAfterWorktreeReplacement(t *testing.T) {
	inspectedGeneration := "0123456789abcdef0123456789abcdef"
	entry := &registry.WorktreeEntry{Path: "/worktrees/replaced"}
	report := Report{Repositories: []RepositoryReport{{
		Worktrees: []shared.Entry{{
			Path: entry.Path, Exists: true, Generation: inspectedGeneration,
			GenerationStatus: shared.GenerationValid,
		}},
		Findings: []Finding{{
			Code: RegistryGenerationMismatch, Path: entry.Path, Fixable: true,
		}},
	}}}
	var swapped bool
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{compareAndSwap: func(string, *registry.WorktreeEntry, *registry.WorktreeEntry) (bool, error) {
			swapped = true
			return true, nil
		}},
		RegistryEntries: []*registry.WorktreeEntry{entry},
		PathExists:      func(string) (bool, error) { return true, nil },
		WithIdentity: func(_ context.Context, path, expected string, operation func(*shared.Scope) error) error {
			assert.Equal(t, entry.Path, path)
			assert.Equal(t, inspectedGeneration, expected)
			return &shared.ConditionError{Reason: shared.ReasonGenerationChanged, Path: path}
		},
	}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.False(t, swapped)
}

func TestFixerIgnoresGenerationChangeFromRealGitAdapter(t *testing.T) {
	const (
		inspectedGeneration   = "0123456789abcdef0123456789abcdef"
		replacementGeneration = "fedcba9876543210fedcba9876543210"
	)
	repositoryPath := newMaintenanceTestRepository(t)
	worktreePath := filepath.Join(t.TempDir(), "replacement")
	g := gitadapter.New(repositoryPath)
	_, err := g.RunCommand("branch", "replacement")
	require.NoError(t, err)
	_, err = g.RunCommand("worktree", "add", worktreePath, "replacement")
	require.NoError(t, err)
	gitDir, err := shared.ReadWorktreeBacklink(t.Context(), worktreePath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(
		filepath.Join(gitDir, "kwt-generation"),
		[]byte(replacementGeneration+"\n"),
		0o600,
	))
	entry := &registry.WorktreeEntry{Path: worktreePath}
	report := Report{Repositories: []RepositoryReport{{
		Worktrees: []shared.Entry{{
			Path: worktreePath, Exists: true, Generation: inspectedGeneration,
			GenerationStatus: shared.GenerationValid,
		}},
		Findings: []Finding{{
			Code: RegistryGenerationMismatch, Path: worktreePath, Fixable: true,
		}},
	}}}
	var swapped bool
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{compareAndSwap: func(
			string,
			*registry.WorktreeEntry,
			*registry.WorktreeEntry,
		) (bool, error) {
			swapped = true
			return true, nil
		}},
		RegistryEntries: []*registry.WorktreeEntry{entry},
		PathExists:      func(string) (bool, error) { return true, nil },
	}

	err = fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.False(t, swapped)
}

func TestFixerAdoptsGenerationThroughSymlinkedRegistryPath(t *testing.T) {
	gitGeneration := "0123456789abcdef0123456789abcdef"
	realParent := t.TempDir()
	realPath := filepath.Join(realParent, "workspace")
	require.NoError(t, os.Mkdir(realPath, 0o755))
	aliasParent := filepath.Join(t.TempDir(), "worktrees-link")
	if err := os.Symlink(realParent, aliasParent); err != nil {
		t.Skipf("symbolic links are not supported on this filesystem: %v", err)
	}
	entry := &registry.WorktreeEntry{
		Path: filepath.Join(aliasParent, "workspace"), Branch: "topic",
	}
	report := Report{Repositories: []RepositoryReport{{
		Worktrees: []shared.Entry{{
			Path:             realPath,
			Exists:           true,
			Generation:       gitGeneration,
			GenerationStatus: shared.GenerationValid,
		}},
		Findings: []Finding{{
			Code: RegistryGenerationMismatch, Path: entry.Path, Fixable: true,
		}},
	}}}
	var swapped bool
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{compareAndSwap: func(path string, expected, replacement *registry.WorktreeEntry) (bool, error) {
			assert.Equal(t, entry.Path, path)
			assert.Equal(t, entry, expected)
			require.NotNil(t, replacement)
			assert.Equal(t, gitGeneration, replacement.Generation)
			swapped = true
			return true, nil
		}},
		RegistryEntries: []*registry.WorktreeEntry{entry},
		PathExists:      func(string) (bool, error) { return true, nil },
		WithIdentity: func(_ context.Context, _ string, _ string, operation func(*shared.Scope) error) error {
			return operation(nil)
		},
	}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.True(t, swapped)
}

func TestFixerPreservesAmbiguousFinding(t *testing.T) {
	var mutationCalls int
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{},
		MaintainRepository: func(context.Context, string, shared.MaintenanceRequest) (shared.Inventory, error) {
			mutationCalls++
			return shared.Inventory{}, nil
		},
		PathExists: func(string) (bool, error) {
			mutationCalls++
			return false, nil
		},
	}
	report := Report{Repositories: []RepositoryReport{{
		Root: "/repos/widget",
		Findings: []Finding{{
			Code: AmbiguousWorktreeBacklink, Path: "/worktrees/topic", Fixable: false,
		}},
	}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Zero(t, mutationCalls)
}

func TestFixerRepairsProjectAfterRegistryCleanup(t *testing.T) {
	const generation = "0123456789abcdef0123456789abcdef"
	expected := models.Project{
		Repository: "https://github.com/acme/widget.git", Name: "Widget",
		Path: "~/old/widget", LastTouched: "2026-08-01T12:00:00Z",
	}
	entry := &registry.WorktreeEntry{Path: "/worktrees/stale", Generation: generation}
	condition := &ProjectRepairCondition{
		Action: RelocateProject, Expected: config.ProjectRegistration{Persisted: expected},
		TargetRoot: "/repos/widget", TargetCommonDir: "/repos/widget/.git",
		TargetRepository: "github.com/acme/widget",
	}
	var calls []string
	fixer := &Fixer{
		Registry: &fakeRegistryMutator{unregister: func(string, string) (bool, error) {
			calls = append(calls, "registry")
			return true, nil
		}},
		RegistryEntries: []*registry.WorktreeEntry{entry},
		Projects: &fakeProjectMutator{relocate: func(_ context.Context, got config.ProjectRegistration, replacement models.Project) (bool, error) {
			calls = append(calls, "project")
			assert.Equal(t, expected, got.Persisted)
			assert.Equal(t, models.Project{
				Repository: "github.com/acme/widget", Name: "Widget",
				Path: "/repos/widget", LastTouched: "2026-08-01T12:00:00Z",
			}, replacement)
			return true, nil
		}},
		InspectRepository: func(path string) (RepositorySnapshot, error) {
			calls = append(calls, "inspect")
			assert.Equal(t, condition.TargetRoot, path)
			return RepositorySnapshot{
				Root: condition.TargetRoot, CommonDir: condition.TargetCommonDir,
				RepositoryIdentity: condition.TargetRepository,
			}, nil
		},
		PathExists: func(path string) (bool, error) {
			return path != entry.Path && path != "/old/widget", nil
		},
	}
	report := Report{Repositories: []RepositoryReport{{Findings: []Finding{
		{Code: StaleRegistryEntry, Path: entry.Path, Fixable: true},
		{Code: ProjectPathMoved, Path: "/old/widget", Fixable: true, ProjectRepair: condition},
	}}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Equal(t, []string{"registry", "inspect", "project"}, calls)
}

func TestFixerRevalidatesProjectRepair(t *testing.T) {
	base := ProjectRepairCondition{
		Action: RelocateProject,
		Expected: config.ProjectRegistration{Persisted: models.Project{
			Repository: "github.com/acme/widget", Path: "/old/widget",
		}},
		TargetRoot: "/repos/widget", TargetCommonDir: "/repos/widget/.git",
		TargetRepository: "github.com/acme/widget",
	}
	tests := []struct {
		name       string
		oldExists  bool
		statErr    error
		snapshot   RepositorySnapshot
		inspectErr error
		wantErr    string
	}{
		{name: "old path recreated", oldExists: true},
		{name: "target root changed", snapshot: RepositorySnapshot{Root: "/repos/replacement", CommonDir: base.TargetCommonDir, RepositoryIdentity: base.TargetRepository}},
		{name: "target common directory changed", snapshot: RepositorySnapshot{Root: base.TargetRoot, CommonDir: "/repos/other/.git", RepositoryIdentity: base.TargetRepository}},
		{name: "target identity changed", snapshot: RepositorySnapshot{Root: base.TargetRoot, CommonDir: base.TargetCommonDir, RepositoryIdentity: "github.com/other/widget"}},
		{name: "old path access failure", statErr: errors.New("permission denied"), wantErr: "recheck configured project path"},
		{name: "target inspection failure", inspectErr: errors.New("repository unavailable"), wantErr: "recheck project relocation target"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			condition := base
			var mutations int
			fixer := &Fixer{
				Projects: &fakeProjectMutator{relocate: func(context.Context, config.ProjectRegistration, models.Project) (bool, error) {
					mutations++
					return true, nil
				}},
				PathExists: func(string) (bool, error) { return tt.oldExists, tt.statErr },
				InspectRepository: func(string) (RepositorySnapshot, error) {
					return tt.snapshot, tt.inspectErr
				},
			}
			report := Report{Repositories: []RepositoryReport{{Findings: []Finding{{
				Code: ProjectPathMoved, Path: "/old/widget", Fixable: true,
				ProjectRepair: &condition,
			}}}}}

			err := fixer.Fix(t.Context(), report)

			assert.Zero(t, mutations)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func TestFixerRemovesOnlyFixableStaleProjectByCAS(t *testing.T) {
	expected := models.Project{Repository: "github.com/acme/widget", Path: "~/old/widget"}
	var calls int
	fixer := &Fixer{
		Projects: &fakeProjectMutator{remove: func(_ context.Context, got config.ProjectRegistration) (bool, error) {
			calls++
			assert.Equal(t, expected, got.Persisted)
			return false, nil
		}},
		PathExists: func(string) (bool, error) { return false, nil },
	}
	report := Report{Repositories: []RepositoryReport{{Findings: []Finding{
		{Code: StaleProjectRegistration, Path: "/old/widget", Fixable: true, ProjectRepair: &ProjectRepairCondition{Action: RemoveProject, Expected: config.ProjectRegistration{Persisted: expected}}},
		{Code: AmbiguousProjectRelocation, Path: "/other/widget", Fixable: false},
	}}}}

	err := fixer.Fix(t.Context(), report)

	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

type fakeRegistryMutator struct {
	unregister      func(string, string) (bool, error)
	compareAndSwap  func(string, *registry.WorktreeEntry, *registry.WorktreeEntry) (bool, error)
	compareAliases  func([]*registry.WorktreeEntry, *registry.WorktreeEntry) (bool, error)
	acquireCreation func(string) (func() error, bool, error)
}

type fakeProjectMutator struct {
	remove   func(context.Context, config.ProjectRegistration) (bool, error)
	relocate func(context.Context, config.ProjectRegistration, models.Project) (bool, error)
}

func (f *fakeProjectMutator) RemoveProject(
	ctx context.Context,
	expected config.ProjectRegistration,
) (bool, error) {
	if f.remove == nil {
		return false, nil
	}
	return f.remove(ctx, expected)
}

func (f *fakeProjectMutator) RelocateProject(
	ctx context.Context,
	expected config.ProjectRegistration,
	replacement models.Project,
) (bool, error) {
	if f.relocate == nil {
		return false, nil
	}
	return f.relocate(ctx, expected, replacement)
}

func (f *fakeRegistryMutator) UnregisterIfGeneration(path, generation string) (bool, error) {
	if f.unregister == nil {
		return false, nil
	}
	return f.unregister(path, generation)
}

func (f *fakeRegistryMutator) CompareAndSwap(
	path string,
	expected *registry.WorktreeEntry,
	replacement *registry.WorktreeEntry,
) (bool, error) {
	if f.compareAndSwap == nil {
		return false, nil
	}
	return f.compareAndSwap(path, expected, replacement)
}

func (f *fakeRegistryMutator) CompareAndSwapAliases(
	expected []*registry.WorktreeEntry,
	retained *registry.WorktreeEntry,
) (bool, error) {
	if f.compareAliases == nil {
		return false, nil
	}
	return f.compareAliases(expected, retained)
}

func (f *fakeRegistryMutator) AcquireCreation(path string) (func() error, bool, error) {
	if f.acquireCreation == nil {
		return func() error { return nil }, true, nil
	}
	return f.acquireCreation(path)
}

func TestInventoryAndGenerationGuardsShareMutationScope(t *testing.T) {
	root := newMaintenanceTestRepository(t)
	base := t.TempDir()
	path := filepath.Join(base, "topic")
	_, err := gitadapter.New(root).RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	discovered, err := discovery.DiscoverGlobalWorktreesContext(t.Context(), base, nil)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	generation := discovered[0].Generation
	require.NotEmpty(t, generation)
	fixer := &Fixer{}
	fixer.setDefaults()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = fixer.WithIdentity(ctx, path, generation, func(scope *shared.Scope) error {
		listed, err := scope.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
		require.NoError(t, err)
		require.Len(t, listed, 2)
		got, err := scope.ReadIdentity(ctx, path, "kwt-generation")
		require.NoError(t, err)
		require.Equal(t, generation, got)
		return nil
	})
	require.NoError(t, err)
	dir, err := shared.ReadWorktreeBacklink(t.Context(), path)
	require.NoError(t, err)
	replacement := "fedcba9876543210fedcba9876543210"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kwt-generation"), []byte(replacement+"\n"), 0o600))
	called := false
	err = fixer.WithIdentity(ctx, path, generation, func(*shared.Scope) error { called = true; return nil })
	var changed *shared.ConditionError
	require.ErrorAs(t, err, &changed)
	require.Equal(t, shared.ReasonGenerationChanged, changed.Reason)
	require.False(t, called)
	discovered, err = discovery.DiscoverGlobalWorktreesContext(ctx, base, nil)
	require.NoError(t, err)
	require.Equal(t, replacement, discovered[0].Generation)
}

func TestDoctorDropsOnlyReplacedRegistration(t *testing.T) {
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	first := gitadapter.New(newMaintenanceTestRepository(t))
	second := gitadapter.New(newMaintenanceTestRepository(t))
	run := func(g *gitadapter.Git, args ...string) string {
		t.Helper()
		output, err := g.RunCommand(args...)
		require.NoError(t, err)
		return strings.TrimSpace(output)
	}
	firstPath, secondPath := run(first, "rev-parse", "--show-toplevel"), run(second, "rev-parse", "--show-toplevel")
	inspect := func() Report {
		t.Helper()
		inspector := NewInspector(&models.Config{
			Projects: []models.Project{{Path: firstPath}, {Path: secondPath}},
			Worktree: models.WorktreeConfig{BaseDir: baseDir},
		}, nil, nil)
		report, err := inspector.Inspect(t.Context())
		require.NoError(t, err)
		return report
	}
	replacedFinding := func(report Report, path string) *Finding {
		t.Helper()
		var found *Finding
		for _, repository := range report.Repositories {
			for _, finding := range repository.Findings {
				if pathKey(finding.Path) == pathKey(path) && finding.Code != MissingGeneration {
					require.Nil(t, found, "more than one finding for %s", path)
					found = &finding
				}
			}
		}
		return found
	}
	// replace registers path in the first repository, deletes it, and lets the
	// second repository take it over with an uncommitted file inside.
	replace := func(name string) (path, stale string) {
		t.Helper()
		path = filepath.Join(baseDir, name)
		branch := filepath.Base(name)
		run(first, "worktree", "add", "-b", branch, path)
		stale = run(gitadapter.New(path), "rev-parse", "--absolute-git-dir")
		require.NoError(t, os.RemoveAll(path))
		run(second, "worktree", "add", "-b", branch, path)
		require.NoError(t, os.WriteFile(filepath.Join(path, "notes"), []byte("keep"), 0o600))
		return path, stale
	}

	replaced, stale := replace("replaced")
	foreign := run(gitadapter.New(replaced), "rev-parse", "--absolute-git-dir")
	locked, lockedStale := replace("locked")
	require.NoError(t, os.WriteFile(filepath.Join(lockedStale, "locked"), nil, 0o600))
	// The original checkout was moved aside, so it still uses its registration.
	moved := filepath.Join(baseDir, "moved")
	run(first, "worktree", "add", "-b", "moved", moved)
	movedStale := run(gitadapter.New(moved), "rev-parse", "--absolute-git-dir")
	require.NoError(t, os.Rename(moved, moved+"-aside"))
	run(second, "worktree", "add", "-b", "moved", moved)
	outer := filepath.Join(baseDir, "outer")
	run(first, "worktree", "add", "-b", "outer", outer)
	nested, nestedStale := replace(filepath.Join("outer", "nested"))
	link := filepath.Join(baseDir, "link")
	run(first, "worktree", "add", "-b", "link", link)
	linkStale := run(gitadapter.New(link), "rev-parse", "--absolute-git-dir")
	require.NoError(t, os.RemoveAll(link))
	target := filepath.Join(baseDir, "target")
	run(second, "worktree", "add", "-b", "target", target)
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symbolic links are not supported on this filesystem: %v", err)
	}
	clone, cloneStale := replace(filepath.Join("outer", "clone"))
	run(second, "worktree", "remove", "--force", clone)
	run(second, "clone", secondPath, clone)
	// linkTo replaces a recorded path with a symbolic link to target.
	linkTo := func(name, target string) (path, stale string) {
		t.Helper()
		path = filepath.Join(baseDir, name)
		run(first, "worktree", "add", "-b", filepath.Base(name), path)
		stale = run(gitadapter.New(path), "rev-parse", "--absolute-git-dir")
		require.NoError(t, os.RemoveAll(path))
		require.NoError(t, os.Symlink(target, path))
		return path, stale
	}
	outside, unrecorded := filepath.Join(baseDir, "outside"), filepath.Join(outer, "unrecorded")
	run(second, "worktree", "add", "-b", "outside", outside)
	nestedLink, nestedLinkStale := linkTo(filepath.Join("outer", "nested-link"), outside)
	run(second, "worktree", "add", "-b", "unrecorded", unrecorded)
	crossLink, crossLinkStale := linkTo("cross-link", unrecorded)
	report := inspect()

	finding := replacedFinding(report, replaced)
	require.NotNil(t, finding)
	assert.Equal(t, ReplacedWorktreeRegistration, finding.Code)
	assert.True(t, finding.Fixable)
	for _, path := range []string{locked, moved, nested, link, clone, nestedLink, crossLink} {
		finding := replacedFinding(report, path)
		require.NotNil(t, finding, path)
		assert.False(t, finding.Fixable, path)
	}

	assert.Contains(t, replacedFinding(report, nested).Remediation, "out of "+outer+" with git worktree move")
	assert.Contains(t, replacedFinding(report, clone).Remediation, "Move the clone out of "+outer)
	assert.Contains(t, replacedFinding(report, nestedLink).Remediation, "Remove the symbolic link")
	assert.Contains(t, replacedFinding(report, crossLink).Remediation, "out of "+outer)

	require.NoError(t, (&Fixer{}).Fix(t.Context(), report))

	assert.NoDirExists(t, stale)
	for _, kept := range []string{
		foreign, lockedStale, movedStale, nestedStale, linkStale, cloneStale, nestedLinkStale, crossLinkStale,
	} {
		assert.DirExists(t, kept)
	}
	contents, err := os.ReadFile(filepath.Join(replaced, "notes"))
	require.NoError(t, err)
	assert.Equal(t, "keep", string(contents))
	assert.Equal(t, "replaced", run(gitadapter.New(replaced), "branch", "--show-current"))
	assert.NotEmpty(t, run(first, "rev-parse", "refs/heads/replaced"))
	assert.Nil(t, replacedFinding(inspect(), replaced))
}

// Git's repair rewrites the .git file at every recorded path, so it must not run
// while a kept registration still points at another repository's checkout.
func TestFixerSkipsBacklinkRepairWhileReplacedRegistrationRemains(t *testing.T) {
	firstPath := newMaintenanceTestRepository(t)
	first := gitadapter.New(firstPath)
	second := gitadapter.New(newMaintenanceTestRepository(t))
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path, broken := filepath.Join(parent, "topic"), filepath.Join(parent, "broken")
	for _, args := range [][]string{
		{"worktree", "add", "-b", "topic", path},
		{"worktree", "add", "-b", "broken", broken},
		{"worktree", "lock", path},
	} {
		_, err := first.RunCommand(args...)
		require.NoError(t, err)
	}
	require.NoError(t, os.RemoveAll(path))
	_, err = second.RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	foreign, err := os.ReadFile(filepath.Join(path, ".git"))
	require.NoError(t, err)
	outdated := "gitdir: " + filepath.Join(parent, "gone") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(broken, ".git"), []byte(outdated), 0o600))
	inspector := NewInspector(&models.Config{Projects: []models.Project{{Path: firstPath}}}, nil, nil)
	report, err := inspector.Inspect(t.Context())
	require.NoError(t, err)
	require.Zero(t, report.Summary.FixableFindings)
	actions := make(map[FindingCode]string)
	for _, finding := range report.Repositories[0].Findings {
		actions[finding.Code] = finding.Remediation
	}
	assert.Contains(t, actions[BrokenWorktreeBacklink], "Resolve the finding for "+path)
	assert.Contains(t, actions[ReplacedWorktreeRegistration], "From "+report.Repositories[0].Root+", run git worktree unlock")

	require.NoError(t, (&Fixer{}).Fix(t.Context(), report))

	current, err := os.ReadFile(filepath.Join(path, ".git"))
	require.NoError(t, err)
	assert.Equal(t, string(foreign), string(current))
	current, err = os.ReadFile(filepath.Join(broken, ".git"))
	require.NoError(t, err)
	assert.Equal(t, outdated, string(current))
}

func TestFixerKeepsRegistrationWhenReplacementChanged(t *testing.T) {
	firstPath := newMaintenanceTestRepository(t)
	first := gitadapter.New(firstPath)
	second := gitadapter.New(newMaintenanceTestRepository(t))
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(parent, "topic")
	_, err = first.RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	stale, err := shared.ReadWorktreeBacklink(t.Context(), path)
	require.NoError(t, err)
	aside := path + "-aside"
	require.NoError(t, os.Rename(path, aside))
	_, err = second.RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	inspector := NewInspector(&models.Config{Projects: []models.Project{{Path: firstPath}}}, nil, nil)
	report, err := inspector.Inspect(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, report.Summary.FixableFindings)

	// The owner restores its own checkout between inspection and repair.
	require.NoError(t, os.RemoveAll(path))
	require.NoError(t, os.Rename(aside, path))
	require.NoError(t, (&Fixer{}).Fix(t.Context(), report))

	assert.DirExists(t, stale)
	assert.FileExists(t, filepath.Join(path, "README.md"))
}

// Removal refuses to delete a nested checkout only while it is registered, so
// the containing worktree must be looked up again under the repository lock.
func TestFixerKeepsReplacedRegistrationThatBecameNested(t *testing.T) {
	firstPath := newMaintenanceTestRepository(t)
	first := gitadapter.New(firstPath)
	second := gitadapter.New(newMaintenanceTestRepository(t))
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	container, outer := filepath.Join(parent, "container"), filepath.Join(parent, "outer")
	path := filepath.Join(container, "topic")
	_, err = first.RunCommand("worktree", "add", "-b", "outer", outer)
	require.NoError(t, err)
	_, err = first.RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	stale, err := shared.ReadWorktreeBacklink(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(path))
	_, err = second.RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	inspector := NewInspector(&models.Config{Projects: []models.Project{{Path: firstPath}}}, nil, nil)
	report, err := inspector.Inspect(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, report.Summary.FixableFindings)

	outerGitDir, err := shared.ReadWorktreeBacklink(t.Context(), outer)
	require.NoError(t, err)
	require.NoError(t, os.Rename(filepath.Join(outer, ".git"), filepath.Join(container, ".git")))
	require.NoError(t, os.WriteFile(
		filepath.Join(outerGitDir, "gitdir"), []byte(filepath.Join(container, ".git")+"\n"), 0o600,
	))
	require.NoError(t, (&Fixer{}).Fix(t.Context(), report))

	assert.DirExists(t, stale)
	assert.FileExists(t, filepath.Join(path, "README.md"))
}

// The checkout that used the record may have been moved where kwt cannot find
// it, so a record holding work that exists nowhere else must survive.
func TestDoctorKeepsReplacedRegistrationWithUnsavedState(t *testing.T) {
	for _, state := range []string{"staged changes", "detached commit"} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/late=%t", state, late), func(t *testing.T) {
				first, firstPath, path, moved, stale := replacedRecord(t, "topic")
				change := func() {
					args := []string{"--git-dir=" + stale, "--work-tree=" + moved, "add", "staged"}
					if state == "detached commit" {
						args = []string{"--git-dir=" + stale, "update-ref", "--no-deref", "HEAD", "refs/heads/topic"}
					}
					require.NoError(t, os.WriteFile(filepath.Join(moved, "staged"), []byte("work"), 0o600))
					_, err := first.RunCommand(args...)
					require.NoError(t, err)
				}
				if !late {
					change()
				}
				inspector := NewInspector(&models.Config{Projects: []models.Project{{Path: firstPath}}}, nil, nil)
				report, err := inspector.Inspect(t.Context())
				require.NoError(t, err)
				if late {
					require.Equal(t, 1, report.Summary.FixableFindings)
					change()
				} else {
					_, finding := inspectReplacedRecord(t, firstPath, path)
					require.False(t, finding.Fixable)
					assert.Contains(t, finding.Remediation, "To keep this work")
					assert.Contains(t, finding.Remediation, "delete the record directory ")
					assert.Contains(t, finding.Remediation, "Do not delete the worktree path")
				}

				require.NoError(t, (&Fixer{}).Fix(t.Context(), report))

				assert.DirExists(t, stale)
				assert.NoFileExists(t, filepath.Join(stale, "index.lock"))
				assert.NoFileExists(t, filepath.Join(stale, "HEAD.lock"))
			})
		}
	}
}

// replacedRecord returns a first repository whose worktree was moved to moved
// while a second repository took over path, and the record left at stale.
func replacedRecord(t *testing.T, name string) (first *gitadapter.Git, root, path, moved, stale string) {
	t.Helper()
	root = newMaintenanceTestRepository(t)
	first = gitadapter.New(root)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path, moved = filepath.Join(parent, name), filepath.Join(parent, "moved")
	if dir := filepath.Dir(name); dir != "." {
		_, err = first.RunCommand("worktree", "add", "-b", dir, filepath.Join(parent, dir))
		require.NoError(t, err)
	}
	_, err = first.RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	stale, err = shared.ReadWorktreeBacklink(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, os.Rename(path, moved))
	_, err = gitadapter.New(newMaintenanceTestRepository(t)).RunCommand("worktree", "add", "-b", "topic", path)
	require.NoError(t, err)
	return first, root, path, moved, stale
}

func inspectReplacedRecord(t *testing.T, root, path string) (Report, Finding) {
	t.Helper()
	report, err := NewInspector(&models.Config{Projects: []models.Project{{Path: root}}}, nil, nil).Inspect(t.Context())
	require.NoError(t, err)
	for _, finding := range report.Repositories[0].Findings {
		if finding.Code == ReplacedWorktreeRegistration && pathKey(finding.Path) == pathKey(path) {
			return report, finding
		}
	}
	require.Fail(t, "no replaced registration finding")
	return Report{}, Finding{}
}

// Git takes these locks before it changes the index or HEAD, so a held lock
// means the moved worktree is in use.
func TestFixerKeepsReplacedRegistrationGitHasLocked(t *testing.T) {
	for _, name := range []string{"index.lock", "HEAD.lock"} {
		t.Run(name, func(t *testing.T) {
			_, root, path, _, stale := replacedRecord(t, "topic")
			report, finding := inspectReplacedRecord(t, root, path)
			require.True(t, finding.Fixable)
			lock := filepath.Join(stale, name)
			require.NoError(t, os.WriteFile(lock, nil, 0o600))

			require.NoError(t, (&Fixer{}).Fix(t.Context(), report))

			assert.FileExists(t, lock)
			_, finding = inspectReplacedRecord(t, root, path)
			assert.False(t, finding.Fixable)
			assert.Contains(t, finding.Remediation, filepath.Join("topic", name))
			assert.NoFileExists(t, filepath.Join(stale, map[string]string{"index.lock": "HEAD.lock", "HEAD.lock": "index.lock"}[name]))
		})
	}
}

// Staging must not succeed between the check for unsaved work and the deletion,
// because the deletion would discard it.
func TestFixerBlocksStagingWhileItChecksReplacedRegistration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Git shim is a POSIX shell script")
	}
	_, root, path, moved, stale := replacedRecord(t, "topic")
	report, _ := inspectReplacedRecord(t, root, path)
	require.NoError(t, os.WriteFile(filepath.Join(moved, "late"), []byte("work"), 0o600))
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shim := t.TempDir()
	result := filepath.Join(shim, "result")
	script := "#!/bin/sh\n" +
		"case \"$*\" in *diff-index*) ;; *) exec '" + realGit + "' \"$@\" ;; esac\n" +
		"'" + realGit + "' \"$@\"; status=$?\n" +
		"if '" + realGit + "' --git-dir='" + stale + "' --work-tree='" + moved + "' add late 2>/dev/null; then echo staged; else echo refused; fi >'" + result + "'\n" +
		"exit $status\n"
	require.NoError(t, os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755))
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))

	require.NoError(t, (&Fixer{}).Fix(t.Context(), report))

	outcome, err := os.ReadFile(result)
	require.NoError(t, err)
	assert.Equal(t, "refused\n", string(outcome))
}

// Advice that empties the recorded path lets the next repair delete the record,
// so it must come after the steps that save the record's work.
func TestDoctorAdvisesSavingWorkBeforeOtherSteps(t *testing.T) {
	first, root, path, moved, stale := replacedRecord(t, filepath.Join("outer", "topic"))
	require.NoError(t, os.WriteFile(filepath.Join(moved, "staged"), []byte("work"), 0o600))
	_, err := first.RunCommand("--git-dir="+stale, "--work-tree="+moved, "add", "staged")
	require.NoError(t, err)

	_, finding := inspectReplacedRecord(t, root, path)

	assert.False(t, finding.Fixable)
	assert.Contains(t, finding.Message, "staged changes")
	save, move := strings.Index(finding.Remediation, "To keep this work"), strings.Index(finding.Remediation, "git worktree move")
	assert.GreaterOrEqual(t, save, 0)
	assert.Greater(t, move, save)

	// Following the advice with an empty folder must bring the work back.
	recovered := filepath.Join(t.TempDir(), "recovered")
	require.NoError(t, os.Mkdir(recovered, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(recovered, ".git"), []byte("gitdir: "+stale+"\n"), 0o600))
	backlink, err := os.ReadFile(filepath.Join(stale, "gitdir"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stale, "gitdir"), []byte(filepath.Join(recovered, ".git")+"\n"), 0o600))
	staged, err := gitadapter.New(recovered).RunCommand("show", ":staged")
	require.NoError(t, err)
	assert.Equal(t, "work", staged)
	report, err := NewInspector(&models.Config{Projects: []models.Project{{Path: root}}}, nil, nil).Inspect(t.Context())
	require.NoError(t, err)
	for _, finding := range report.Repositories[0].Findings {
		assert.NotEqual(t, ReplacedWorktreeRegistration, finding.Code)
	}
	require.NoError(t, os.WriteFile(filepath.Join(stale, "gitdir"), backlink, 0o600))

	require.NoError(t, os.Remove(filepath.Join(stale, "index")))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "index"), []byte("damaged"), 0o600))
	_, finding = inspectReplacedRecord(t, root, path)
	assert.False(t, finding.Fixable)
	assert.Contains(t, finding.Message, "could not be checked")
	assert.NotContains(t, finding.Remediation, "delete")
	assert.NotContains(t, finding.Remediation, "git worktree move")
}
