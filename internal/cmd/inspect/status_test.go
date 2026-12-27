package inspect

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func TestCollectWorktreeStatusesGlobalPreservesRegisteredRepository(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0755))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "init", "-b", "main"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "remote", "add", "origin", "https://github.com/fork/repo.git"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.name", "Test User"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.email", "test@example.com"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "commit", "--allow-empty", "-m", "initial"))

	resetStatusTestFlags(t)
	statusGlobal = true
	statuses, err := collectWorktreeStatuses(t.Context(), &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
		Projects: []models.Project{{
			Path:       repoDir,
			Repository: "github.com/upstream/repo",
		}},
	}, ui.New(&models.UIConfig{}))

	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, "github.com/upstream/repo", statuses[0].Repository)
}

func TestCollectWorktreeStatusesLocalUsesCanonicalLocalRepository(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0755))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "init", "-b", "main"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.name", "Test User"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.email", "test@example.com"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "commit", "--allow-empty", "-m", "initial"))
	cmdtest.ChangeDir(t, repoDir)

	want, err := worktree.RepositoryInfoFromLocalPath(repoDir)
	require.NoError(t, err)
	resetStatusTestFlags(t)
	statuses, err := collectWorktreeStatuses(t.Context(), &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
	}, ui.New(&models.UIConfig{}))

	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, want.FullPath, statuses[0].Repository)
}

func TestCollectWorktreeStatusesReturnsPerWorktreeFailure(t *testing.T) {
	repoDir := t.TempDir()
	require.NoError(t, cmdStatusTestGit(t, repoDir, "init", "-b", "main"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.name", "Test User"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.email", "test@example.com"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "commit", "--allow-empty", "-m", "initial"))
	linked := filepath.Join(t.TempDir(), "broken-linked-worktree")
	require.NoError(t, cmdStatusTestGit(t, repoDir, "worktree", "add", "-b", "topic", linked))
	index := filepath.Join(repoDir, ".git", "worktrees", filepath.Base(linked), "index")
	require.NoError(t, os.WriteFile(index, []byte("damaged"), 0o600))
	cmdtest.ChangeDir(t, repoDir)
	resetStatusTestFlags(t)

	statuses, err := collectWorktreeStatuses(t.Context(), &models.Config{}, ui.New(&models.UIConfig{}))

	assert.Nil(t, statuses)
	require.Error(t, err)
	assert.Contains(t, err.Error(), filepath.Base(linked))

	// A deleted folder is only a warning, so the other worktrees stay visible.
	require.NoError(t, os.RemoveAll(linked))
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = stderr
	statuses, err = collectWorktreeStatuses(t.Context(), &models.Config{}, ui.New(&models.UIConfig{}))
	os.Stderr = origStderr
	require.NoError(t, stderr.Close())
	require.NoError(t, err)
	require.Len(t, statuses, 2)
	assert.Equal(t, "main", statuses[0].Branch)
	assert.Equal(t, models.WorktreeStatusClean, statuses[0].Status)
	assert.Equal(t, "topic", statuses[1].Branch)
	assert.Equal(t, models.WorktreeStatusUnknown, statuses[1].Status)
	warning, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	assert.Contains(t, string(warning), statuses[1].Path)
}

func resetStatusTestFlags(t *testing.T) {
	t.Helper()
	origGlobal, origStaleDays := statusGlobal, statusStaleDays
	t.Cleanup(func() {
		statusGlobal, statusStaleDays = origGlobal, origStaleDays
	})
	statusGlobal = false
	statusStaleDays = 14
}

func cmdStatusTestGit(t *testing.T, dir string, args ...string) error {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	return cmd.Run()
}

func TestCalculateSummary(t *testing.T) {
	tests := []struct {
		name     string
		statuses []*models.WorktreeStatus
		want     statusSummary
	}{
		{
			name:     "empty statuses",
			statuses: []*models.WorktreeStatus{},
			want:     statusSummary{Total: 0, Modified: 0, Clean: 0, Stale: 0},
		},
		{
			name: "mixed statuses",
			statuses: []*models.WorktreeStatus{
				{Status: models.WorktreeStatusClean},
				{Status: models.WorktreeStatusModified},
				{Status: models.WorktreeStatusModified},
				{Status: models.WorktreeStatusStale},
			},
			want: statusSummary{Total: 4, Modified: 2, Clean: 1, Stale: 1},
		},
		{
			name: "all clean",
			statuses: []*models.WorktreeStatus{
				{Status: models.WorktreeStatusClean},
				{Status: models.WorktreeStatusClean},
			},
			want: statusSummary{Total: 2, Modified: 0, Clean: 2, Stale: 0},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calculateSummary(tt.statuses)
			if got != tt.want {
				t.Errorf("calculateSummary() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFilterStatuses(t *testing.T) {
	statuses := []*models.WorktreeStatus{
		{Branch: "main", Status: models.WorktreeStatusClean},
		{Branch: "edited", Status: models.WorktreeStatusModified, GitStatus: models.GitStatus{Modified: 1}},
		{Branch: "staged", Status: models.WorktreeStatusStaged, GitStatus: models.GitStatus{Staged: 1}},
		{Branch: "conflicted", Status: models.WorktreeStatusConflict, GitStatus: models.GitStatus{Conflicts: 1}},
		{Branch: "old", Status: models.WorktreeStatusStale},
		{Branch: "old-edited", Status: models.WorktreeStatusStale, GitStatus: models.GitStatus{Untracked: 1}},
		{Branch: "old-staged", Status: models.WorktreeStatusStale, GitStatus: models.GitStatus{Staged: 1}},
		{Branch: "missing", Status: models.WorktreeStatusUnknown},
	}

	tests := []struct {
		name   string
		filter string
		want   int
	}{
		{
			name:   "filter modified",
			filter: "modified",
			want:   5,
		},
		{
			name:   "filter clean",
			filter: "clean",
			want:   1,
		},
		{
			name:   "filter stale",
			filter: "stale",
			want:   3,
		},
		{
			name:   "filter staged",
			filter: "staged",
			want:   2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := filterStatuses(statuses, tt.filter)
			if len(got) != tt.want {
				t.Errorf("filterStatuses() returned %d items, want %d", len(got), tt.want)
			}
		})
	}
}
