package safeguard

import (
	"io"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func TestOpeningTurnsHooksOnBeforeTheWorkspaceStarts(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	repo := cmdtest.NewRepo(t)
	cmdtest.Git(t, repo, "branch", "topic")
	path := filepath.Join(t.TempDir(), "topic")
	created, err := worktree.New(git.New(repo), &models.Config{}).Create(t.Context(), worktree.CreateOptions{Path: path, Branch: "topic"})
	require.NoError(t, err)
	hooksPath := func() string {
		output, _ := git.New(path).RunCommand("config", "--get", "core.hooksPath")
		return output
	}
	require.Contains(t, hooksPath(), "empty-hooks", "hooks stay off until the worktree is opened")
	// The record is complete before the first open, so only the checkout itself
	// shows that its hooks are still off.
	require.NoError(t, worktree.RecordOpened(t.Context(), path, created.IdentityValue))
	require.False(t, worktree.CanOpenWithoutLock(t.Context(), path, created.IdentityValue))

	err = OpenReviewed(t.Context(), path, created.IdentityValue, nil, io.Discard, func() error {
		require.Empty(t, hooksPath())
		return nil
	})

	require.NoError(t, err)
	reg, err := registry.New()
	require.NoError(t, err)
	require.False(t, reg.IsUnreviewedRemoteSource(path))
	if runtime.GOOS != "windows" { // Windows keeps the lock file, so opening still waits.
		require.True(t, worktree.CanOpenWithoutLock(t.Context(), path, created.IdentityValue))
	}
}

func TestCompletionOmitsEntriesWithoutRepository(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: filepath.Join(t.TempDir(), "checkout"), Branch: "feature"}))
	// Older kwt versions saved a login. The masked name would not select the worktree.
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Repository: "https://user:secret@example.com/acme/widget.git", Path: filepath.Join(t.TempDir(), "old"), Branch: "topic"}))
	completions, _ := cli.GlobalWorktreeCompletions(nil, nil, "")
	require.Empty(t, completions)
}
