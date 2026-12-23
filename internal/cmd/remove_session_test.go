package cmd

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/pkg/models"
)

func TestRemoveForceStopsOnlyRemovedWorktreeSession(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	for _, refused := range []bool{false, true} {
		name := map[bool]string{false: "removed", true: "removal refused"}[refused]
		t.Run(name, func(t *testing.T) {
			resetFleetCommandDeps(t)
			resetRemoveCommandFlags(t)
			publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {}
			repoPath, baseDir := newTUITestRepo(t), t.TempDir()
			initCommandTestConfig(t, baseDir)
			t.Chdir(repoPath)
			server := tmux.NewTmuxCommandForSocketWithStripNames("tmux", tmux.KWTServerSocketName, nil)
			for _, branch := range []string{"topic", "other"} {
				path, session := filepath.Join(baseDir, branch), "kwt-wt-repo-"+branch+"-01234567"
				runTUITestGit(t, repoPath, "worktree", "add", "-b", branch, path)
				generation := tuiTestWorktreeGeneration(t, repoPath, path)
				require.NoError(t, server.RunCommandContext(t.Context(), "new-session", "-d", "-s", session, "sleep", "60"))
				t.Cleanup(func() {
					_ = server.RunCommandContext(context.WithoutCancel(t.Context()), "kill-session", "-t", "="+session)
				})
				require.NoError(t, server.SetOptionContext(t.Context(), session, "@kwt-workspace-generation", generation))
			}
			if refused {
				runTUITestGit(t, repoPath, "worktree", "lock", filepath.Join(baseDir, "topic"))
			}
			removeForce = true

			cmd, _, _ := fleetTestCommand()
			err := runRemove(cmd, []string{"topic"})

			assert.Equal(t, refused, err != nil)
			assert.Equal(t, refused, server.HasSession("kwt-wt-repo-topic-01234567"))
			assert.True(t, server.HasSession("kwt-wt-repo-other-01234567"))
		})
	}
}

func TestRemoveAbsolutePathKeepsSimilarWorktree(t *testing.T) {
	for _, name := range []string{"primary checkout", "no checkout"} {
		t.Run(name, func(t *testing.T) {
			resetFleetCommandDeps(t)
			resetRemoveCommandFlags(t)
			repoPath := newTUITestRepo(t)
			baseDir := repoPath + "-worktrees" // The scan of baseDir does not list repoPath.
			initCommandTestConfig(t, baseDir)
			linked := filepath.Join(baseDir, "topic-2")
			runTUITestGit(t, repoPath, "worktree", "add", "-b", "topic-2", linked)
			target := repoPath
			if name == "no checkout" {
				target = filepath.Join(baseDir, "topic")
			}
			t.Chdir(repoPath)
			removeForce = true

			cmd, _, _ := fleetTestCommand()
			for _, removeGlobal = range []bool{false, true} {
				require.Error(t, runRemove(cmd, []string{target}))
				assert.DirExists(t, linked)
			}
		})
	}
}
