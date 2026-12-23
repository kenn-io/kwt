package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/tmux"
	dashboard "go.kenn.io/kwt/internal/tui"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

const removalTestSession = "kwt-wt-widget-topic-01234567"

func processRefusal(pids string) error {
	return service.NewError(service.Conflict, "worktree is in use by PIDs "+pids, true, map[string]any{
		"reason": lifecycle.ProcessWorkingDirectoryLive, "process_ids": pids,
	}, nil)
}

type removalSessionFixture struct {
	repoPath string
	row      dashboard.Row
	sessions *workspaceRuntime.Sessions
	command  *tmux.TmuxCommand
	panePID  int32
}

// newRemovalSessionFixture opens a kwt session for a worktree on a tmux server
// in its own socket directory, which TMUX_TMPDIR also names.
func newRemovalSessionFixture(t *testing.T) removalSessionFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux is unavailable on Windows")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	socketDir, err := os.MkdirTemp("/tmp", "kwt-blockers-")
	require.NoError(t, err)
	t.Setenv("TMUX_TMPDIR", socketDir)
	t.Setenv("KWT_HOME", t.TempDir())
	command := tmux.NewTmuxCommandInTempDirWithStripNames("tmux", socketDir, nil)
	t.Cleanup(func() {
		// Test contexts are canceled before cleanup runs.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = command.RunCommandContext(ctx, "kill-server")
		require.NoError(t, os.RemoveAll(socketDir))
	})
	repoPath := newTUITestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "topic")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "topic", worktreePath)
	generation := tuiTestWorktreeGeneration(t, repoPath, worktreePath)
	require.NoError(t, tmux.NewWorkspaceRunner(command, nil).EnsureWithGeneration(
		t.Context(), removalTestSession, worktreePath, generation, tmux.BlankLayout(),
	))
	panes, err := command.SessionPanePIDsContext(t.Context(), removalTestSession)
	require.NoError(t, err)
	require.Len(t, panes, 1)
	return removalSessionFixture{
		repoPath: repoPath,
		row: dashboard.Row{
			Entry: &discovery.GlobalWorktreeEntry{
				Path: worktreePath, Branch: "topic", Generation: generation,
			},
			SessionName: removalTestSession,
		},
		sessions: workspaceRuntime.New(nil, tmux.WorkspaceSessionsOptions{
			Command: "tmux", KWTServerTempDir: socketDir, DefaultServerTempDir: socketDir,
		}),
		command: command,
		panePID: panes[0],
	}
}

func (f removalSessionFixture) backend() *tuiBackend {
	backend := newTUIBackendWithLaunchDir(&models.Config{}, "")
	backend.liveEndpoints = f.sessions.LiveEndpoints
	backend.cleanupEndpoint = f.sessions.KillMatching
	backend.panePIDs = f.sessions.PanePIDs
	return backend
}

func TestRemoveNamesTheWorktreesOwnSession(t *testing.T) {
	fixture := newRemovalSessionFixture(t)
	resetRemoveCommandFlags(t)
	removeDaemonWorktree = func(context.Context, kwt.RemovalRequest) (kwt.RemovalResult, error) {
		return kwt.RemovalResult{}, processRefusal(fmt.Sprint(fixture.panePID))
	}

	_, err := removeWorktreeForCommand(t.Context(), &models.Config{}, kwt.RemovalRequest{
		RepositoryPath: fixture.repoPath, Path: fixture.row.Entry.Path,
		ExpectedGeneration: fixture.row.Entry.Generation,
	})

	require.ErrorContains(t, err, "kwt tmux kill "+removalTestSession)
	assert.NotContains(t, err.Error(), "--force")
	assert.True(t, service.IsCode(err, service.Conflict))
	assert.True(t, fixture.command.HasSession(removalTestSession))
}

func TestRemoveNamesTheCallingCommand(t *testing.T) {
	if runtime.GOOS == "linux" {
		// The test harness hides the host process table.
		t.Setenv("HOST_PROC", "/proc")
	}
	refusal := processRefusal(fmt.Sprintf("%d,%d", os.Getppid(), os.Getpid()))

	blockers := classifyRemovalBlockers(t.Context(), blockingProcessIDs(refusal), nil)
	err := blockers.explain(refusal, "/src/widget")

	assert.Equal(t, []int32{int32(os.Getppid()), int32(os.Getpid())}, blockers.caller)
	assert.Empty(t, blockers.others)
	require.ErrorContains(t, err, "run kwt from another directory, such as /src/widget")
}

func TestRemoveKeepsTheRefusalForUnrelatedProcesses(t *testing.T) {
	refusal := processRefusal("2147483647")

	blockers := classifyRemovalBlockers(t.Context(), blockingProcessIDs(refusal), nil)

	assert.Same(t, refusal, blockers.explain(refusal, "/src/widget"))
}

func TestRemoveLocalNamesUnreadableWorktree(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}
	resetRemoveCommandFlags(t)
	resetFleetCommandDeps(t)
	repoPath := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	worktreePath := filepath.Join(t.TempDir(), "unreadable")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "unreadable", worktreePath)
	_ = tuiTestWorktreeGeneration(t, repoPath, worktreePath)
	require.NoError(t, os.Chmod(worktreePath, 0))
	t.Cleanup(func() { _ = os.Chmod(worktreePath, 0o755) })
	t.Chdir(repoPath)

	cmd, _, _ := fleetTestCommand()
	err := runRemove(cmd, []string{"unreadable"})

	require.ErrorContains(t, err, worktreePath)
	assert.ErrorContains(t, err, "permission denied")
}

func TestTUIBackendRemoveWorktreeStopsItsOwnBlockingSession(t *testing.T) {
	fixture := newRemovalSessionFixture(t)
	backend := fixture.backend()
	backend.removeWorktree = func(
		ctx context.Context,
		request kwt.RemovalRequest,
	) (kwt.RemovalResult, error) {
		running, err := process.PidExistsWithContext(ctx, fixture.panePID)
		require.NoError(t, err)
		if running {
			return kwt.RemovalResult{}, processRefusal(fmt.Sprint(fixture.panePID))
		}
		return kwt.RemovalResult{Path: request.Path, WorktreeRemoved: true}, nil
	}

	err := backend.RemoveWorktree(t.Context(), fixture.row, false)

	require.NoError(t, err)
	assert.False(t, fixture.command.HasSession(removalTestSession))
}

func TestTUIBackendRemoveWorktreeKeepsSessionWhenRemovalCannotSucceed(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(*testing.T, removalSessionFixture) string
		want    string
	}{
		{
			name: "another process also uses the worktree",
			prepare: func(_ *testing.T, fixture removalSessionFixture) string {
				return fmt.Sprintf("%d,2147483647", fixture.panePID)
			},
			want: "PID 2147483647",
		},
		{
			name: "the worktree changed since the dashboard read its status",
			prepare: func(t *testing.T, fixture removalSessionFixture) string {
				require.NoError(t, os.WriteFile(
					filepath.Join(fixture.row.Entry.Path, "new.txt"), []byte("new\n"), 0o600,
				))
				return fmt.Sprint(fixture.panePID)
			},
			want: "uncommitted changes",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRemovalSessionFixture(t)
			pids := test.prepare(t, fixture)
			backend := fixture.backend()
			backend.removeWorktree = func(context.Context, kwt.RemovalRequest) (kwt.RemovalResult, error) {
				return kwt.RemovalResult{}, processRefusal(pids)
			}

			err := backend.RemoveWorktree(t.Context(), fixture.row, false)

			require.ErrorContains(t, err, test.want)
			assert.True(t, fixture.command.HasSession(removalTestSession))
		})
	}
}

func TestTUIBackendRemoveWorktreeDiscardsChangesWithoutForce(t *testing.T) {
	repoPath := newTUITestRepo(t)
	worktreePath := filepath.Join(t.TempDir(), "discard")
	runTUITestGit(t, repoPath, "worktree", "add", "-b", "discard", worktreePath)
	backend := newTUIBackendWithLaunchDir(&models.Config{}, "")
	var request kwt.RemovalRequest
	backend.removeWorktree = func(_ context.Context, got kwt.RemovalRequest) (kwt.RemovalResult, error) {
		request = got
		return kwt.RemovalResult{}, errors.New("stop here")
	}

	err := backend.RemoveWorktree(t.Context(), dashboard.Row{Entry: &discovery.GlobalWorktreeEntry{
		Path: worktreePath, Branch: "discard", CommitHash: "0123456789abcdef",
		Generation: tuiTestWorktreeGeneration(t, repoPath, worktreePath),
	}}, true)

	require.ErrorContains(t, err, "stop here")
	assert.True(t, request.DiscardChanges)
	assert.False(t, request.Force, "force would also skip the live-process check")
}
