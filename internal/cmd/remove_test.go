package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/finder"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

type refreshRequiredRemovalError struct{}

func (refreshRequiredRemovalError) Error() string {
	return "worktree removal outcome is indeterminate"
}

func (refreshRequiredRemovalError) RefreshRequired() bool {
	return true
}

func TestRemoveLocalDelegatesMutationToDaemon(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)
	worktreePath := filepath.Join(t.TempDir(), "daemon-remove")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "daemon-remove", worktreePath)
	var request kwt.RemovalRequest
	removeDaemonWorktree = func(
		_ context.Context,
		input kwt.RemovalRequest,
	) (kwt.RemovalResult, error) {
		request = input
		return kwt.RemovalResult{
			Path: input.Path, Branch: "daemon-remove", WorktreeRemoved: true,
		}, nil
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"daemon-remove"})

	require.NoError(t, err)
	assert.Equal(t, utils.PathKey(worktreePath), utils.PathKey(request.Path))
	assert.Equal(t, utils.PathKey(repoPath), utils.PathKey(request.RepositoryPath))
	assert.NotEmpty(t, request.ExpectedGeneration)
	assert.DirExists(t, worktreePath, "only the daemon service may perform the mutation")
}

func TestRemoveLocalPublishesOnceAfterSuccessfulRemoval(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	worktreePath := filepath.Join(t.TempDir(), "remove-local")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-local", worktreePath)

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
		assert.NoDirExists(t, worktreePath, "publish should run after removal")
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"task7/remove-local"})

	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

func TestRemoveLocalPublishesForIndeterminateDaemonOutcome(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)
	worktreePath := filepath.Join(t.TempDir(), "remove-local-indeterminate")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "remove-local-indeterminate", worktreePath)
	removeDaemonWorktree = func(
		context.Context,
		kwt.RemovalRequest,
	) (kwt.RemovalResult, error) {
		return kwt.RemovalResult{}, refreshRequiredRemovalError{}
	}
	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"remove-local-indeterminate"})

	require.ErrorContains(t, err, "worktree removal outcome is indeterminate")
	assert.Equal(t, 1, calls)
	assert.DirExists(t, worktreePath)
}

func TestRemoveLocalUnregistersLegacyEntry(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)
	worktreePath := filepath.Join(t.TempDir(), "remove-local-legacy")
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"task7/remove-local-legacy",
		worktreePath,
	)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:                   worktreePath,
		Branch:                 "task7/remove-local-legacy",
		UnreviewedRemoteSource: true,
	}))

	cmd, _, _ := fleetTestCommand()
	err = runRemove(cmd, []string{"task7/remove-local-legacy"})

	require.NoError(t, err)
	refreshedRegistry, err := registry.New()
	require.NoError(t, err)
	_, registered := refreshedRegistry.Get(worktreePath)
	assert.False(t, registered)
}

func TestRemoveLocalCompletesBookkeepingAfterGitDeregistersWithResidualFiles(
	t *testing.T,
) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX shell wrapper")
	}
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)
	worktreePath := filepath.Join(t.TempDir(), "remove-local-residual")
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"task7/remove-local-residual",
		worktreePath,
	)
	removeIfGeneration = tuiTestWorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:       worktreePath,
		Branch:     "task7/remove-local-residual",
		Generation: removeIfGeneration,
	}))

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	wrapperDir := t.TempDir()
	wrapperPath := filepath.Join(wrapperDir, "git")
	wrapper := `#!/bin/sh
if [ "$1" = "worktree" ] && [ "$2" = "remove" ]; then
	"$REAL_GIT" "$@" || exit $?
	mkdir -p "$3"
	printf 'created during removal\n' > "$3/residual"
	printf "error: failed to delete '%s': Directory not empty\n" "$3" >&2
	exit 1
fi
exec "$REAL_GIT" "$@"
`
	require.NoError(t, os.WriteFile(wrapperPath, []byte(wrapper), 0755))
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	publishCalls := 0
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		publishCalls++
	}
	cmd, _, _ := fleetTestCommand()
	setRemoveGenerationFlag(t, cmd, removeIfGeneration)

	err = runRemove(cmd, []string{worktreePath})

	require.ErrorContains(
		t,
		err,
		"worktree removed, but files remain at ",
	)
	assert.Equal(t, 1, publishCalls)
	assert.FileExists(t, filepath.Join(worktreePath, "residual"))
	refreshedRegistry, registryErr := registry.New()
	require.NoError(t, registryErr)
	_, registered := refreshedRegistry.Get(worktreePath)
	assert.False(t, registered)
}

func TestRemoveLocalRejectsRecreatedWorktree(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	worktreePath := filepath.Join(t.TempDir(), "remove-replacement")
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"task7/remove-replacement",
		worktreePath,
	)
	removeIfGeneration = tuiTestWorktreeGeneration(t, repoPath, worktreePath)
	runTUITestGit(t, repoPath, "worktree", "remove", worktreePath)
	runTUITestGit(t, repoPath, "branch", "-D", "task7/remove-replacement")
	runTUITestGit(
		t,
		repoPath,
		"worktree",
		"add",
		"-b",
		"task7/remove-replacement",
		worktreePath,
	)

	cmd, _, _ := fleetTestCommand()
	setRemoveGenerationFlag(t, cmd, removeIfGeneration)
	err := runRemove(cmd, []string{worktreePath})

	require.ErrorContains(t, err, "generation changed")
	assert.DirExists(t, worktreePath)
}

func TestRemoveRejectsExplicitInvalidGeneration(t *testing.T) {
	tests := []struct {
		name       string
		generation string
	}{
		{name: "empty", generation: ""},
		{name: "malformed", generation: "not-a-generation"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetFleetCommandDeps(t)
			resetRemoveCommandFlags(t)

			repoPath := newTUITestRepo(t)
			initCommandTestConfig(t, t.TempDir())
			t.Chdir(repoPath)
			worktreePath := filepath.Join(t.TempDir(), "remove-invalid")
			runTUITestGit(
				t,
				repoPath,
				"worktree",
				"add",
				"-b",
				"task7/remove-invalid",
				worktreePath,
			)

			cmd, _, _ := fleetTestCommand()
			setRemoveGenerationFlag(t, cmd, tt.generation)

			err := runRemove(cmd, []string{worktreePath})

			require.ErrorContains(
				t,
				err,
				"--if-generation must be a 32-character hexadecimal value",
			)
			assert.DirExists(t, worktreePath)
		})
	}
}

func TestRequestedRemovalConditionsRequiresCompleteSessionAuthority(t *testing.T) {
	resetRemoveCommandFlags(t)
	cmd := removalConditionTestCommand()
	require.NoError(t, cmd.Flags().Set("if-generation", "0123456789abcdef0123456789abcdef"))
	require.NoError(t, cmd.Flags().Set("if-session-name", "kwt-workspace-topic"))
	require.NoError(t, cmd.Flags().Set("if-session-server-pid", "41"))
	require.NoError(t, cmd.Flags().Set("if-session-id", "$3"))

	_, err := requestedRemovalConditions(cmd)

	require.ErrorContains(t, err, "complete tmux session identity")
}

func TestRequestedRemovalConditionsCapturesAbsentSessionGuard(t *testing.T) {
	resetRemoveCommandFlags(t)
	cmd := removalConditionTestCommand()
	require.NoError(t, cmd.Flags().Set("if-generation", "0123456789abcdef0123456789abcdef"))
	require.NoError(t, cmd.Flags().Set("if-session-name", "kwt-workspace-topic"))
	require.NoError(t, cmd.Flags().Set("if-session-absent", "true"))

	conditions, err := requestedRemovalConditions(cmd)

	require.NoError(t, err)
	require.NotNil(t, conditions.session)
	assert.Equal(t, "kwt-workspace-topic", conditions.session.SessionName)
	assert.True(t, conditions.session.Absent)
}

func TestRemoveLocalDoesNotPublishOnDryRun(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	removeDryRun = true
	worktreePath := filepath.Join(t.TempDir(), "remove-local-dry-run")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-local-dry-run", worktreePath)

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"task7/remove-local-dry-run"})

	require.NoError(t, err)
	assert.Zero(t, calls)
	assert.DirExists(t, worktreePath)
}

func TestRemoveLocalDoesNotPublishWhenEveryRemovalFails(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	worktreePath := filepath.Join(t.TempDir(), "remove-local-dirty")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-local-dirty", worktreePath)
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "dirty.txt"), []byte("dirty"), 0644))

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"task7/remove-local-dirty"})

	require.ErrorContains(t, err, "contains modified or untracked files")
	assert.Zero(t, calls)
	assert.DirExists(t, worktreePath)
}

func TestRemoveLocalPublishesWhenWorktreeRemovedButBranchDeleteFails(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)

	deleteBranch = true
	worktreePath := filepath.Join(t.TempDir(), "remove-local-branch-delete-fails")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-local-branch-delete-fails", worktreePath)
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "change.txt"), []byte("change"), 0644))
	runTUITestGit(t, worktreePath, "add", ".")
	runTUITestGit(t, worktreePath, "commit", "-m", "unmerged worktree commit")
	removeIfGeneration = tuiTestWorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:       worktreePath,
		Branch:     "task7/remove-local-branch-delete-fails",
		Generation: removeIfGeneration,
	}))

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
		assert.NoDirExists(t, worktreePath, "publish should run when the worktree was removed")
	}

	cmd, _, _ := fleetTestCommand()
	setRemoveGenerationFlag(t, cmd, removeIfGeneration)
	err = runRemove(cmd, []string{"task7/remove-local-branch-delete-fails"})

	require.ErrorContains(t, err, "worktree removed but failed to delete branch")
	assert.Equal(t, 1, calls)
	assert.NoDirExists(t, worktreePath)
	refreshedRegistry, registryErr := registry.New()
	require.NoError(t, registryErr)
	_, registered := refreshedRegistry.Get(worktreePath)
	assert.False(t, registered)
}

func TestRemoveLocalFailsWhenBranchDeleteFailsWithoutGenerationGuard(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repoPath)
	deleteBranch = true
	worktreePath := filepath.Join(t.TempDir(), "remove-local-unguarded-branch")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "remove-local-unguarded-branch", worktreePath)
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "change.txt"), []byte("change"), 0644))
	runTUITestGit(t, worktreePath, "add", ".")
	runTUITestGit(t, worktreePath, "commit", "-m", "unmerged worktree commit")
	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"remove-local-unguarded-branch"})

	require.ErrorContains(t, err, "worktree removed but failed to delete branch")
	assert.Equal(t, 1, calls)
	assert.NoDirExists(t, worktreePath)
}

func TestRemoveGlobalPublishesOnceAfterSuccessfulRemoval(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	baseDir := t.TempDir()
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, baseDir)
	t.Chdir(t.TempDir())

	removeGlobal = true
	worktreePath := filepath.Join(baseDir, "remove-global")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-global", worktreePath)

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
		assert.NoDirExists(t, worktreePath, "publish should run after global removal")
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"task7/remove-global"})

	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

func TestRemoveSelectedNestedWorktreesInOneRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		// record returns the paths Git records for the outer and inner worktrees.
		record func(t *testing.T, outer, inner string) (string, string)
	}{
		{name: "plain paths", record: func(_ *testing.T, outer, inner string) (string, string) { return outer, inner }},
		{name: "outer recorded through a longer alias", record: func(t *testing.T, outer, inner string) (string, string) {
			alias := filepath.Join(t.TempDir(), "a", "b", "c", "d", "alias")
			require.NoError(t, os.MkdirAll(filepath.Dir(alias), 0o755))
			linkOrSkip(t, filepath.Dir(outer), alias)
			return filepath.Join(alias, filepath.Base(outer)), inner
		}},
		{name: "inner recorded through a shorter alias", record: func(t *testing.T, outer, inner string) (string, string) {
			alias := filepath.Join(filepath.Dir(filepath.Dir(outer)), "alias")
			linkOrSkip(t, filepath.Dir(inner), alias)
			return outer, filepath.Join(alias, filepath.Base(inner))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetFleetCommandDeps(t)
			resetRemoveCommandFlags(t)
			repoPath := newTUITestRepo(t)
			initCommandTestConfig(t, t.TempDir())
			t.Chdir(repoPath)
			require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".git", "info", "exclude"), []byte("agents/\n"), 0o644))
			outer := filepath.Join(t.TempDir(), "worktrees", "outer")
			inner := filepath.Join(outer, "agents", "inner")
			runTUITestGit(t, repoPath, "worktree", "add", "-b", "outer", outer)
			runTUITestGit(t, repoPath, "worktree", "add", "-b", "inner", inner)
			recordedOuter, recordedInner := tc.record(t, outer, inner)
			for name, path := range map[string]string{"outer": recordedOuter, "inner": recordedInner} {
				gitDirFile := filepath.Join(repoPath, ".git", "worktrees", name, "gitdir")
				require.NoError(t, os.WriteFile(gitDirFile, []byte(filepath.ToSlash(path)+"/.git\n"), 0o644))
			}
			oldSelect := selectWorktreesToRemove
			t.Cleanup(func() { selectWorktreesToRemove = oldSelect })
			selectWorktreesToRemove = func(_ *finder.Finder, worktrees []models.Worktree) ([]models.Worktree, error) {
				require.Len(t, worktrees, 2)
				slices.SortFunc(worktrees, func(a, b models.Worktree) int { return strings.Compare(b.Branch, a.Branch) })
				require.Equal(t, "outer", worktrees[0].Branch, "the outer worktree must be selected first")
				return worktrees, nil
			}
			cmd, _, _ := fleetTestCommand()

			require.NoError(t, runRemove(cmd, nil))
			assert.NoDirExists(t, outer)
		})
	}
}

func linkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestMatchGlobalRemovalEntriesPrefersExactPath(t *testing.T) {
	exactPath := filepath.Join(t.TempDir(), "foo")
	exact := &discovery.GlobalWorktreeEntry{
		Path:   exactPath,
		Branch: "task/foo",
	}
	prefix := &discovery.GlobalWorktreeEntry{
		Path:   exactPath + "-old",
		Branch: "task/foo-old",
	}

	matches := matchGlobalRemovalEntries(
		[]*discovery.GlobalWorktreeEntry{exact, prefix},
		exactPath,
	)

	require.Len(t, matches, 1)
	assert.Same(t, exact, matches[0])
}

func TestMatchGlobalRemovalEntriesNormalizesWindowsSeparators(t *testing.T) {
	exact := &discovery.GlobalWorktreeEntry{
		Path:   `C:/work/foo`,
		Branch: "task/foo",
	}
	prefix := &discovery.GlobalWorktreeEntry{
		Path:   `C:/work/foo-old`,
		Branch: "task/foo-old",
	}

	matches := matchGlobalRemovalEntries(
		[]*discovery.GlobalWorktreeEntry{exact, prefix},
		`C:\work\foo`,
	)

	require.Len(t, matches, 1)
	assert.Same(t, exact, matches[0])
}

func TestMatchGlobalRemovalEntriesPreservesUnixLiteralBackslash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("backslash is a path separator on Windows")
	}
	baseDir := t.TempDir()
	literal := &discovery.GlobalWorktreeEntry{
		Path:   filepath.Join(baseDir, `foo\bar`),
		Branch: "literal-backslash",
	}
	slashed := &discovery.GlobalWorktreeEntry{
		Path:   filepath.Join(baseDir, "foo", "bar"),
		Branch: "slash-separated",
	}

	matches := matchGlobalRemovalEntries(
		[]*discovery.GlobalWorktreeEntry{literal, slashed},
		literal.Path,
	)

	require.Len(t, matches, 1)
	assert.Same(t, literal, matches[0])
}

func TestRemoveGlobalDoesNotPublishOnDryRun(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	baseDir := t.TempDir()
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, baseDir)
	t.Chdir(t.TempDir())

	removeGlobal = true
	removeDryRun = true
	worktreePath := filepath.Join(baseDir, "remove-global-dry-run")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-global-dry-run", worktreePath)

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"task7/remove-global-dry-run"})

	require.NoError(t, err)
	assert.Zero(t, calls)
	assert.DirExists(t, worktreePath)
}

func TestRemoveGlobalDoesNotPublishWhenEveryRemovalFails(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	baseDir := t.TempDir()
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, baseDir)
	t.Chdir(t.TempDir())

	removeGlobal = true
	worktreePath := filepath.Join(baseDir, "remove-global-dirty")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-global-dirty", worktreePath)
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "dirty.txt"), []byte("dirty"), 0644))

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
	}

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"task7/remove-global-dirty"})

	require.ErrorContains(t, err, "contains modified or untracked files")
	assert.Zero(t, calls)
	assert.DirExists(t, worktreePath)
}

func TestRemoveGlobalPublishesWhenWorktreeRemovedButBranchDeleteFails(t *testing.T) {
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)

	baseDir := t.TempDir()
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, baseDir)
	t.Chdir(t.TempDir())

	removeGlobal = true
	deleteBranch = true
	worktreePath := filepath.Join(baseDir, "remove-global-branch-delete-fails")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "task7/remove-global-branch-delete-fails", worktreePath)
	require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "change.txt"), []byte("change"), 0644))
	runTUITestGit(t, worktreePath, "add", ".")
	runTUITestGit(t, worktreePath, "commit", "-m", "unmerged worktree commit")
	removeIfGeneration = tuiTestWorktreeGeneration(t, repoPath, worktreePath)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:       worktreePath,
		Branch:     "task7/remove-global-branch-delete-fails",
		Generation: removeIfGeneration,
	}))

	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
		calls++
		assert.NoDirExists(t, worktreePath, "publish should run when the global worktree was removed")
	}

	cmd, _, _ := fleetTestCommand()
	setRemoveGenerationFlag(t, cmd, removeIfGeneration)
	err = runRemove(cmd, []string{"task7/remove-global-branch-delete-fails"})

	require.ErrorContains(t, err, "worktree removed but failed to delete branch")
	assert.Equal(t, 1, calls)
	assert.NoDirExists(t, worktreePath)
	refreshedRegistry, registryErr := registry.New()
	require.NoError(t, registryErr)
	_, registered := refreshedRegistry.Get(worktreePath)
	assert.False(t, registered)
}

// Another clone can take over the path of a worktree that was nested inside a
// second one. Removing the outer worktree must never delete that clone's files.
func TestRemovePreservesReplacedCheckoutInsideWorktree(t *testing.T) {
	for _, tc := range []struct {
		name          string
		force, doctor bool
	}{
		{name: "remove"},
		{name: "force", force: true},
		{name: "remove after doctor fix", doctor: true},
		{name: "force after doctor fix", force: true, doctor: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetFleetCommandDeps(t)
			resetRemoveCommandFlags(t)
			repoPath, otherPath := newTUITestRepo(t), newTUITestRepo(t)
			initCommandTestConfig(t, t.TempDir())
			t.Chdir(repoPath)
			outer := filepath.Join(t.TempDir(), "outer")
			inner := filepath.Join(outer, "inner")
			runTUITestGit(t, repoPath, "worktree", "add", "-b", "outer", outer)
			require.NoError(t, os.WriteFile(filepath.Join(repoPath, ".git", "info", "exclude"), []byte("inner/\n"), 0o644))
			runTUITestGit(t, repoPath, "worktree", "add", "-b", "nested", inner)
			require.NoError(t, os.RemoveAll(inner))
			runTUITestGit(t, otherPath, "worktree", "add", "-b", "nested", inner)
			work := filepath.Join(inner, "uncommitted.txt")
			require.NoError(t, os.WriteFile(work, []byte("keep\n"), 0o644))
			if tc.doctor {
				reg, err := registry.New()
				require.NoError(t, err)
				cfg := &models.Config{Projects: []models.Project{{Path: repoPath}}}
				report, err := doctorInspect(t.Context(), cfg, nil, nil, reg.CreationActive)
				require.NoError(t, err)
				require.NoError(t, doctorApplyFixes(t.Context(), report, reg, nil))
			}
			removeForce = tc.force
			cmd, _, _ := fleetTestCommand()

			err := runRemove(cmd, []string{outer})

			assert.ErrorContains(t, err, "check 'inner' with kwt doctor first and do not delete it, because another repository may own it; it is inside ")
			assert.NotContains(t, err.Error(), "remove 'inner'")
			assert.FileExists(t, work)
			assert.Contains(t, runTUITestGitOutput(t, repoPath, "worktree", "list"), "[outer]")
		})
	}
}

func resetRemoveCommandFlags(t *testing.T) {
	t.Helper()

	oldRemoveForce := removeForce
	oldRemoveDryRun := removeDryRun
	oldRemoveGlobal := removeGlobal
	oldRemoveIfGeneration := removeIfGeneration
	oldRemoveIfSessionName := removeIfSessionName
	oldRemoveIfSessionAbsent := removeIfSessionAbsent
	oldRemoveIfSessionServerPID := removeIfSessionServerPID
	oldRemoveIfSessionID := removeIfSessionID
	oldRemoveIfSessionCreated := removeIfSessionCreated
	oldRemoveIfSessionSocketDirectory := removeIfSessionSocketDirectory
	oldRemoveIfSessionSocketName := removeIfSessionSocketName
	oldDeleteBranch := deleteBranch
	oldForceDeleteBranch := forceDeleteBranch
	oldRemoveDaemonWorktree := removeDaemonWorktree

	t.Cleanup(func() {
		removeForce = oldRemoveForce
		removeDryRun = oldRemoveDryRun
		removeGlobal = oldRemoveGlobal
		removeIfGeneration = oldRemoveIfGeneration
		removeIfSessionName = oldRemoveIfSessionName
		removeIfSessionAbsent = oldRemoveIfSessionAbsent
		removeIfSessionServerPID = oldRemoveIfSessionServerPID
		removeIfSessionID = oldRemoveIfSessionID
		removeIfSessionCreated = oldRemoveIfSessionCreated
		removeIfSessionSocketDirectory = oldRemoveIfSessionSocketDirectory
		removeIfSessionSocketName = oldRemoveIfSessionSocketName
		deleteBranch = oldDeleteBranch
		forceDeleteBranch = oldForceDeleteBranch
		removeDaemonWorktree = oldRemoveDaemonWorktree
	})

	removeForce = false
	removeDryRun = false
	removeGlobal = false
	removeIfGeneration = ""
	removeIfSessionName = ""
	removeIfSessionAbsent = false
	removeIfSessionServerPID = ""
	removeIfSessionID = ""
	removeIfSessionCreated = ""
	removeIfSessionSocketDirectory = ""
	removeIfSessionSocketName = ""
	deleteBranch = false
	forceDeleteBranch = false
	removeDaemonWorktree = func(
		ctx context.Context,
		request kwt.RemovalRequest,
	) (kwt.RemovalResult, error) {
		return kwt.NewRemovalService(kwt.RemovalServiceOptions{
			Home:         os.Getenv("KWT_HOME"),
			ProcessGuard: allowTestRemovalProcesses,
		}).Remove(ctx, request)
	}
}

func allowTestRemovalProcesses(context.Context, string) error { return nil }

func removalConditionTestCommand() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Flags().StringVar(&removeIfGeneration, "if-generation", "", "")
	cmd.Flags().StringVar(&removeIfSessionName, "if-session-name", "", "")
	cmd.Flags().BoolVar(&removeIfSessionAbsent, "if-session-absent", false, "")
	cmd.Flags().StringVar(&removeIfSessionServerPID, "if-session-server-pid", "", "")
	cmd.Flags().StringVar(&removeIfSessionID, "if-session-id", "", "")
	cmd.Flags().StringVar(&removeIfSessionCreated, "if-session-created", "", "")
	cmd.Flags().StringVar(&removeIfSessionSocketDirectory, "if-session-socket-directory", "", "")
	cmd.Flags().StringVar(&removeIfSessionSocketName, "if-session-socket-name", "", "")
	return cmd
}

func TestRequestedRemovalConditionsCarriesNamedSocket(t *testing.T) {
	resetRemoveCommandFlags(t)
	cmd := removalConditionTestCommand()
	require.NoError(t, cmd.Flags().Set("if-generation", "0123456789abcdef0123456789abcdef"))
	require.NoError(t, cmd.Flags().Set("if-session-name", "kwt-topic"))
	require.NoError(t, cmd.Flags().Set("if-session-absent", "true"))
	require.NoError(t, cmd.Flags().Set("if-session-socket-name", "kwt-pr-0123456789abcdef"))

	conditions, err := requestedRemovalConditions(cmd)

	require.NoError(t, err)
	require.NotNil(t, conditions.session)
	assert.Equal(t, "kwt-pr-0123456789abcdef", conditions.session.SocketName)
}

func TestRequestedRemovalConditionsCarriesLegacyNamedSocketDirectory(t *testing.T) {
	resetRemoveCommandFlags(t)
	cmd := removalConditionTestCommand()
	require.NoError(t, cmd.Flags().Set("if-generation", "0123456789abcdef0123456789abcdef"))
	require.NoError(t, cmd.Flags().Set("if-session-name", "kwt-topic"))
	require.NoError(t, cmd.Flags().Set("if-session-absent", "true"))
	require.NoError(t, cmd.Flags().Set("if-session-socket-name", "kwt-pr-0123456789abcdef"))
	require.NoError(t, cmd.Flags().Set("if-session-socket-directory", "/tmp/tmux"))

	conditions, err := requestedRemovalConditions(cmd)

	require.NoError(t, err)
	require.NotNil(t, conditions.session)
	assert.Equal(t, "kwt-pr-0123456789abcdef", conditions.session.SocketName)
	assert.Equal(t, "/tmp/tmux", conditions.session.SocketDirectory)
}

func setRemoveGenerationFlag(
	t *testing.T,
	cmd *cobra.Command,
	generation string,
) {
	t.Helper()
	cmd.Flags().StringVar(&removeIfGeneration, "if-generation", "", "")
	require.NoError(t, cmd.Flags().Set("if-generation", generation))
}
