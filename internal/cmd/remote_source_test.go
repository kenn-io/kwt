package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func TestOpeningTurnsHooksOnBeforeTheWorkspaceStarts(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	repo := newTUITestRepo(t)
	runTUITestGit(t, repo, "branch", "topic")
	path := filepath.Join(t.TempDir(), "topic")
	created, err := worktree.New(git.New(repo), &models.Config{}).Create(t.Context(), worktree.CreateOptions{Path: path, Branch: "topic"})
	require.NoError(t, err)
	hooksPath := func() string {
		output, _ := git.New(path).RunCommand("config", "--get", "core.hooksPath")
		return output
	}
	require.Contains(t, hooksPath(), "empty-hooks", "hooks stay off until the worktree is opened")

	err = openReviewedWorktree(t.Context(), path, created.IdentityValue, nil, func() error {
		require.Empty(t, hooksPath())
		return nil
	})

	require.NoError(t, err)
	reg, err := registry.New()
	require.NoError(t, err)
	require.False(t, reg.IsUnreviewedRemoteSource(path))
}

func TestCompletionOmitsEntriesWithoutRepository(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: filepath.Join(t.TempDir(), "checkout"), Branch: "feature"}))
	completions, _ := getGlobalWorktreeCompletions(nil, nil, "")
	require.Empty(t, completions)
}
