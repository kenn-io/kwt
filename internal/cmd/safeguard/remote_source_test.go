package safeguard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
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
			cmdtest.InitConfig(t, t.TempDir())
			repo := cmdtest.NewRepo(t)
			other := cmdtest.NewRepo(t)
			path := filepath.Join(t.TempDir(), "checkout")
			cmdtest.Git(t, repo, "worktree", "add", "-b", branch, path)
			cmdtest.Git(t, repo, "tag", branch)
			generation, err := cmdtest.OpenWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), path, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
			require.NoError(t, err)
			err = WithCurrentIdentity(t.Context(), repo, path, generation, func() error {
				if tc.redirect {
					t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
					t.Setenv("GIT_WORK_TREE", other)
				}
				RecordOpened(t.Context(), path, generation)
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
	cmdtest.InitConfig(t, t.TempDir())
	repo := cmdtest.NewRepo(t)
	cmdtest.Git(t, repo, "remote", "add", "origin", "https://github.com/acme/widget.git")
	path := filepath.Join(t.TempDir(), "checkout")
	cmdtest.Git(t, repo, "worktree", "add", "-b", "feature", path)
	generation, err := cmdtest.OpenWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), path, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	RecordOpened(t.Context(), path, generation)
	reg, err := registry.New()
	require.NoError(t, err)
	entry, ok := reg.Get(path)
	require.True(t, ok)
	require.Equal(t, "github.com/acme/widget", entry.Repository)
	entry.Hash = "preserved"
	entry.UnreviewedRemoteSource = true
	require.NoError(t, reg.Register(entry))
	cmdtest.Git(t, path, "switch", "-c", "another")
	RecordOpened(t.Context(), path, generation)
	reg, err = registry.New()
	require.NoError(t, err)
	entry, ok = reg.Get(path)
	require.True(t, ok)
	require.Equal(t, "another", entry.Branch)
	require.Equal(t, "preserved", entry.Hash)
	require.False(t, entry.UnreviewedRemoteSource)
}

func TestRecordOpenedWorktreeReportsRegistryFailure(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	previous := newRemoteSourceRegistry
	t.Cleanup(func() { newRemoteSourceRegistry = previous })
	newRemoteSourceRegistry = func() (*registry.Registry, error) { return nil, errors.New("registry unavailable") }
	require.ErrorContains(t, RecordOpened(t.Context(), repo, "123"), "registry unavailable")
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

func TestRecordOpenedWorktreeReportsCanceledInspection(t *testing.T) {
	repo := cmdtest.NewRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, RecordOpened(ctx, repo, "generation"), context.Canceled)
}

func TestRecordOpenedWorktreeLeavesUnchangedRegistryBytes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KWT_HOME", home)
	repo := cmdtest.NewRepo(t)
	generation := cmdtest.EnsureGeneration(t, repo, repo)
	branch, err := ExactBranch(t.Context(), repo)
	require.NoError(t, err)
	entry, err := json.Marshal(map[string]any{"path": repo, "branch": branch, "generation": generation, "future": map[string]any{"v": 3}})
	require.NoError(t, err)
	raw := append(append([]byte("[  "), entry...), []byte("  ]\n")...)
	filename := filepath.Join(home, "registry.json")
	require.NoError(t, os.WriteFile(filename, raw, 0600))
	require.NoError(t, RecordOpened(t.Context(), repo, generation))
	got, err := os.ReadFile(filename)
	require.NoError(t, err)
	require.Equal(t, raw, got)
}
