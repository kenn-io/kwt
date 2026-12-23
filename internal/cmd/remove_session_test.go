package cmd

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

type removalPolicyFixture struct {
	repoPath string
	baseDir  string
}

func newRemovalPolicyFixture(t *testing.T) removalPolicyFixture {
	t.Helper()
	resetFleetCommandDeps(t)
	resetRemoveCommandFlags(t)
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {}
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, baseDir)
	t.Chdir(repoPath)
	return removalPolicyFixture{repoPath: repoPath, baseDir: baseDir}
}

func (f removalPolicyFixture) addWorktree(t *testing.T, branch string) string {
	t.Helper()
	path := filepath.Join(f.baseDir, branch)
	runTUITestGit(t, f.repoPath, "worktree", "add", "-b", branch, path)
	return path
}

// startRemovalTestSession starts a session carrying the markers kwt writes for
// one worktree generation.
func startRemovalTestSession(t *testing.T, socket, session, generation string) *tmux.TmuxCommand {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux is unavailable on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	command := tmux.NewTmuxCommandForSocketWithStripNames("tmux", socket, nil)
	t.Cleanup(func() {
		// Test contexts are canceled before cleanup runs.
		_ = command.RunCommandContext(context.WithoutCancel(t.Context()), "kill-session", "-t", "="+session)
	})
	require.NoError(t, command.RunCommandContext(t.Context(), "new-session", "-d", "-s", session, "sleep", "60"))
	require.NoError(t, command.SetOptionContext(t.Context(), session, "@kwt-workspace-generation", generation))
	require.NoError(t, command.SetOptionContext(t.Context(), session, "@kwt-cleanup-"+generation, "1"))
	return command
}

func TestRemoveForceStopsOnlyTheRemovedWorktreeSession(t *testing.T) {
	for _, tt := range []struct {
		name   string
		global bool
	}{{name: "local"}, {name: "global", global: true}} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newRemovalPolicyFixture(t)
			removed := fixture.addWorktree(t, "topic")
			kept := fixture.addWorktree(t, "other")
			removedSession, keptSession := "kwt-wt-repo-topic-01234567", "kwt-wt-repo-other-89abcdef"
			server := startRemovalTestSession(t, tmux.KWTServerSocketName, removedSession,
				tuiTestWorktreeGeneration(t, fixture.repoPath, removed))
			startRemovalTestSession(t, tmux.KWTServerSocketName, keptSession,
				tuiTestWorktreeGeneration(t, fixture.repoPath, kept))
			published := false
			publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {
				published = true
				assert.True(t, server.HasSession(removedSession),
					"stopping the session can end kwt itself, so it must come last")
			}
			removeForce, removeGlobal = true, tt.global

			cmd, _, _ := fleetTestCommand()
			require.NoError(t, runRemove(cmd, []string{"topic"}))

			assert.NoDirExists(t, removed)
			assert.True(t, published)
			assert.False(t, server.HasSession(removedSession))
			assert.True(t, server.HasSession(keptSession))
		})
	}
}

func TestRemoveForceStopsProtectedPullRequestSession(t *testing.T) {
	fixture := newRemovalPolicyFixture(t)
	path := fixture.addWorktree(t, "pr-topic")
	generation := tuiTestWorktreeGeneration(t, fixture.repoPath, path)
	session := "kwt-wt-widget-pr-topic-01234567"
	require.NoError(t, pullrequest.NewFileStore(prStorePath()).Update(
		t.Context(),
		func(records map[string]pullrequest.Provenance) error {
			records["pr-topic"] = pullrequest.Provenance{
				Repository: "github.com/acme/widget",
				Workspace: pullrequest.Workspace{
					Path: path, Branch: "pr-topic", Repository: "github.com/acme/widget",
					SessionName: session, Generation: generation,
				},
			}
			return nil
		},
	))
	server := startRemovalTestSession(t, tmux.ProtectedWorkspaceSocketName(session, path), session, generation)
	removeForce = true

	cmd, _, _ := fleetTestCommand()
	require.NoError(t, runRemove(cmd, []string{"pr-topic"}))

	assert.NoDirExists(t, path)
	assert.False(t, server.HasSession(session))
}

func TestRemoveForceKeepsSessionWhenWorktreeWasNotRemoved(t *testing.T) {
	fixture := newRemovalPolicyFixture(t)
	path := fixture.addWorktree(t, "topic")
	session := "kwt-wt-repo-topic-01234567"
	server := startRemovalTestSession(t, tmux.KWTServerSocketName, session,
		tuiTestWorktreeGeneration(t, fixture.repoPath, path))
	removeForce = true
	removeDaemonWorktree = func(context.Context, kwt.RemovalRequest) (kwt.RemovalResult, error) {
		return kwt.RemovalResult{}, refreshRequiredRemovalError{}
	}

	cmd, _, _ := fleetTestCommand()
	require.Error(t, runRemove(cmd, []string{"topic"}))

	assert.True(t, server.HasSession(session))
}

func TestRemoveDryRunMarksLockedWorktree(t *testing.T) {
	for _, tt := range []struct {
		name   string
		global bool
	}{{name: "local"}, {name: "global", global: true}} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newRemovalPolicyFixture(t)
			path := fixture.addWorktree(t, "topic")
			removeDryRun, removeGlobal, deleteBranch = true, tt.global, true
			cmd, _, _ := fleetTestCommand()

			unlocked, err := captureListStdout(t, func() error { return runRemove(cmd, []string{"topic"}) })
			require.NoError(t, err)
			runTUITestGit(t, fixture.repoPath, "worktree", "lock", "--reason", "on a removable disk", path)
			locked, err := captureListStdout(t, func() error { return runRemove(cmd, []string{"topic"}) })
			require.NoError(t, err)

			assert.NotContains(t, unlocked, "locked")
			assert.Contains(t, unlocked, "Would delete branch: topic")
			assert.Contains(t, locked, "on a removable disk")
			assert.NotContains(t, locked, "Would delete branch", "a refused removal keeps the branch")
			assert.DirExists(t, path)
		})
	}
}

func TestRemoveRefusesForceDeleteBranchWithoutDeleteBranch(t *testing.T) {
	fixture := newRemovalPolicyFixture(t)
	path := fixture.addWorktree(t, "topic")
	forceDeleteBranch = true

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"topic"})

	require.ErrorContains(t, err, "-b")
	assert.DirExists(t, path)
}

func TestRemoveNamingPrimaryCheckoutSaysItCannotBeRemoved(t *testing.T) {
	for _, tt := range []struct {
		name       string
		withLinked bool
	}{{name: "beside a linked worktree", withLinked: true}, {name: "only checkout"}} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newRemovalPolicyFixture(t)
			if tt.withLinked {
				fixture.addWorktree(t, "topic")
			}

			cmd, _, _ := fleetTestCommand()
			err := runRemove(cmd, []string{"main"})

			require.ErrorContains(t, err, "primary checkout")
			assert.DirExists(t, fixture.repoPath)
		})
	}
}

func TestRemoveForceReportsSessionCleanupFailure(t *testing.T) {
	fixture := newRemovalPolicyFixture(t)
	path := fixture.addWorktree(t, "topic")
	session := "kwt-wt-repo-topic-01234567"
	server := startRemovalTestSession(t, tmux.KWTServerSocketName, session,
		tuiTestWorktreeGeneration(t, fixture.repoPath, path))
	require.NoError(t, os.WriteFile(prStorePath(), []byte("not json"), 0o600))
	removeForce = true

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"topic"})

	require.ErrorContains(t, err, "its session may still run")
	assert.NoDirExists(t, path)
	assert.False(t, server.HasSession(session), "one unreadable record must not keep the shared session")
}
