package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func TestRecordOpenedWorktreeExactBranch(t *testing.T) {
	for _, tc := range []struct {
		name, branch string
		redirect     bool
	}{
		{"tag collision", "feature/tagged", false},
		{"non-breaking space", "feature/ending\u00a0", false},
		{"ambient bindings", "feature/bound", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := tc.branch
			initCommandTestConfig(t, t.TempDir())
			repo := newTUITestRepo(t)
			other := newTUITestRepo(t)
			path := filepath.Join(t.TempDir(), "checkout")
			runTUITestGit(t, repo, "worktree", "add", "-b", branch, path)
			runTUITestGit(t, repo, "tag", branch)
			generation, err := openSharedWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), path, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
			require.NoError(t, err)
			err = withCurrentWorktreeIdentity(t.Context(), repo, path, generation, func() error {
				if tc.redirect {
					t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
					t.Setenv("GIT_WORK_TREE", other)
				}
				recordOpenedWorktree(t.Context(), path, generation)
				return nil
			})
			require.NoError(t, err)
			reg, err := registry.New()
			require.NoError(t, err)
			entry, ok := reg.Get(path)
			require.True(t, ok)
			require.Equal(t, branch, entry.Branch)
		})
	}
}

func TestRecordOpenedWorktreeRefreshesReview(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	repo := newTUITestRepo(t)
	runTUITestGit(t, repo, "remote", "add", "origin", "https://github.com/acme/widget.git")
	path := filepath.Join(t.TempDir(), "checkout")
	runTUITestGit(t, repo, "worktree", "add", "-b", "feature", path)
	generation, err := openSharedWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), path, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	recordOpenedWorktree(t.Context(), path, generation)
	reg, err := registry.New()
	require.NoError(t, err)
	entry, ok := reg.Get(path)
	require.True(t, ok)
	require.Equal(t, "github.com/acme/widget", entry.Repository)
	entry.Hash = "preserved"
	entry.UnreviewedRemoteSource = true
	require.NoError(t, reg.Register(entry))
	runTUITestGit(t, path, "switch", "-c", "another")
	recordOpenedWorktree(t.Context(), path, generation)
	reg, err = registry.New()
	require.NoError(t, err)
	entry, ok = reg.Get(path)
	require.True(t, ok)
	require.Equal(t, "another", entry.Branch)
	require.Equal(t, "preserved", entry.Hash)
	require.False(t, entry.UnreviewedRemoteSource)
}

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

func TestRecordOpenedWorktreeReportsRegistryFailure(t *testing.T) {
	repo := newTUITestRepo(t)
	previous := newRemoteSourceRegistry
	t.Cleanup(func() { newRemoteSourceRegistry = previous })
	newRemoteSourceRegistry = func() (*registry.Registry, error) { return nil, errors.New("registry unavailable") }
	require.ErrorContains(t, recordOpenedWorktree(t.Context(), repo, "123"), "registry unavailable")
}

func TestCompletionOmitsEntriesWithoutRepository(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: filepath.Join(t.TempDir(), "checkout"), Branch: "feature"}))
	completions, _ := getGlobalWorktreeCompletions(nil, nil, "")
	require.Empty(t, completions)
}

func TestRecordOpenedWorktreeReportsCanceledInspection(t *testing.T) {
	repo := newTUITestRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, recordOpenedWorktree(ctx, repo, "generation"), context.Canceled)
}

func TestRecordOpenedWorktreeLeavesUnchangedRegistryBytes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	repo := newTUITestRepo(t)
	generation := ensureTestGeneration(t, repo, repo)
	branch, err := exactWorktreeBranch(t.Context(), repo)
	require.NoError(t, err)
	entry, err := json.Marshal(map[string]any{"path": repo, "branch": branch, "generation": generation, "future": map[string]any{"v": 3}})
	require.NoError(t, err)
	raw := append(append([]byte("[  "), entry...), []byte("  ]\n")...)
	filename := filepath.Join(home, "registry.json")
	require.NoError(t, os.WriteFile(filename, raw, 0600))
	require.NoError(t, recordOpenedWorktree(t.Context(), repo, generation))
	got, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.Equal(t, raw, got)
}
