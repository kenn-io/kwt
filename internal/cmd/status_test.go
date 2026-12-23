package cmd

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/registry"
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
	statusNoFetch = true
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
	changeDir(t, repoDir)

	want, err := worktree.RepositoryInfoFromLocalPath(repoDir)
	require.NoError(t, err)
	resetStatusTestFlags(t)
	statusNoFetch = true
	statuses, err := collectWorktreeStatuses(t.Context(), &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
	}, ui.New(&models.UIConfig{}))

	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, want.FullPath, statuses[0].Repository)
}

func TestStatusWarnsAboutMissingWorktreeAndPrintsOthers(t *testing.T) {
	repoDir, linked := newStatusTestRepositoryWithLinkedWorktree(t)
	require.NoError(t, os.RemoveAll(linked))
	t.Chdir(repoDir)
	resetStatusTestFlags(t)

	var statuses []*models.WorktreeStatus
	_, stderr := captureStatusOutput(t, func() error {
		var err error
		statuses, err = collectWorktreeStatuses(t.Context(), &models.Config{}, nil)
		return err
	})

	byBranch := make(map[string]models.WorktreeState)
	for _, s := range statuses {
		byBranch[s.Branch] = s.Status
	}
	assert.Equal(t, map[string]models.WorktreeState{
		"main":  models.WorktreeStatusClean,
		"topic": models.WorktreeStatusUnknown,
	}, byBranch)
	assert.Contains(t, stderr, filepath.Base(linked))
	assert.Contains(t, stderr, "kwt doctor")
}

func TestCollectWorktreeStatusesReturnsPerWorktreeFailure(t *testing.T) {
	repoDir, linked := newStatusTestRepositoryWithLinkedWorktree(t)
	require.NoError(t, os.Remove(filepath.Join(linked, ".git")))
	t.Chdir(repoDir)
	resetStatusTestFlags(t)
	statusNoFetch = true

	statuses, err := collectWorktreeStatuses(t.Context(), &models.Config{}, ui.New(&models.UIConfig{}))

	assert.Nil(t, statuses)
	require.Error(t, err)
	assert.Contains(t, err.Error(), filepath.Base(linked))
}

func TestStatusRejectsUnknownFilterBeforeStarting(t *testing.T) {
	resetStatusTestFlags(t)
	statusFilter = "chnaged"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	for _, watch := range []bool{false, true} {
		t.Run(fmt.Sprintf("watch=%t", watch), func(t *testing.T) {
			statusWatch = watch
			var runErr error
			stdout, _ := captureStatusOutput(t, func() error {
				runErr = runStatus(cmd, nil)
				return nil
			})
			require.ErrorContains(t, runErr, `"chnaged"`)
			assert.ErrorContains(t, runErr, "changed, staged, conflicted, up to date, inactive")
			assert.Empty(t, stdout)
		})
	}
}

func TestStatusJSONEmitsEmptyArrayWhenFilterMatchesNothing(t *testing.T) {
	stdout, _ := captureStatusOutput(t, func() error {
		return outputJSON(filterStatuses([]*models.WorktreeStatus{{
			Branch: "main", Status: models.WorktreeStatusClean,
		}}, "staged"))
	})
	var output map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(stdout), &output))
	assert.JSONEq(t, `[]`, string(output["worktrees"]))
}

func TestStatusOutputDistinguishesUnknownCountsFromZero(t *testing.T) {
	statuses := []*models.WorktreeStatus{
		{Branch: "skipped"},
		{Branch: "level", GitStatus: models.GitStatus{Ahead: new(0), Behind: new(0)}},
	}

	stdout, _ := captureStatusOutput(t, func() error { return outputJSON(statuses) })
	var output struct {
		Worktrees []struct {
			GitStatus map[string]int `json:"git_status"`
		} `json:"worktrees"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &output))
	require.Len(t, output.Worktrees, 2)
	assert.NotContains(t, output.Worktrees[0].GitStatus, "ahead")
	assert.NotContains(t, output.Worktrees[0].GitStatus, "behind")
	assert.Contains(t, output.Worktrees[1].GitStatus, "ahead")
	assert.Contains(t, output.Worktrees[1].GitStatus, "behind")

	stdout, _ = captureStatusOutput(t, func() error { return outputCSV(statuses) })
	rows, err := csv.NewReader(strings.NewReader(stdout)).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 3)
	for _, column := range []string{"ahead", "behind"} {
		index := slices.Index(rows[0], column)
		require.GreaterOrEqual(t, index, 0)
		assert.Empty(t, rows[1][index])
		assert.Equal(t, "0", rows[2][index])
	}
}

func TestImportedWorktreeReceivesAutomaticStatusAndFleetInspection(t *testing.T) {
	isolateCommandTestHome(t)
	resetStatusTestFlags(t)
	resetFleetCommandDeps(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repoDir := t.TempDir()
	require.NoError(t, cmdStatusTestGit(t, repoDir, "init", "-b", "main"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.name", "Test User"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.email", "test@example.com"))
	require.NoError(t, os.WriteFile(
		filepath.Join(repoDir, "README.md"),
		[]byte("# remote\n"),
		0644,
	))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "add", "."))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "commit", "-m", "Initial commit"))
	require.NoError(t, os.WriteFile(
		filepath.Join(repoDir, "README.md"),
		[]byte("# changed\n"),
		0644,
	))
	builder := newFleetManifestBuilder()
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{
		Path:                   repoDir,
		Branch:                 "main",
		UnreviewedRemoteSource: true,
	}))
	t.Chdir(repoDir)
	statusNoFetch = true
	cfg := &models.Config{
		Fleet: models.FleetConfig{HostID: "host-a"},
		Projects: []models.Project{{
			Repository: "github.com/acme/widget",
			Path:       repoDir,
		}},
	}

	statuses, err := collectWorktreeStatuses(
		t.Context(),
		cfg,
		ui.New(&models.UIConfig{}),
	)
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	require.Equal(t, models.WorktreeStatusModified, statuses[0].Status)
	require.Equal(t, 1, statuses[0].GitStatus.Modified)

	manifest, err := builder.Build(t.Context(), cfg)
	require.NoError(t, err)
	require.Len(t, manifest.Worktrees, 1)
	require.Equal(t, 1, manifest.Worktrees[0].Status.Modified)
}

func resetStatusTestFlags(t *testing.T) {
	t.Helper()
	origGlobal, origNoFetch, origStaleDays := statusGlobal, statusNoFetch, statusStaleDays
	origFilter, origWatch := statusFilter, statusWatch
	t.Cleanup(func() {
		statusGlobal, statusNoFetch, statusStaleDays = origGlobal, origNoFetch, origStaleDays
		statusFilter, statusWatch = origFilter, origWatch
	})
	statusFilter = ""
	statusWatch = false
	statusGlobal = false
	statusNoFetch = false
	statusStaleDays = 14
}

func newStatusTestRepositoryWithLinkedWorktree(t *testing.T) (string, string) {
	t.Helper()
	repoDir := t.TempDir()
	require.NoError(t, cmdStatusTestGit(t, repoDir, "init", "-b", "main"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.name", "Test User"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "config", "user.email", "test@example.com"))
	require.NoError(t, cmdStatusTestGit(t, repoDir, "commit", "--allow-empty", "-m", "initial"))
	linked := filepath.Join(t.TempDir(), "linked-worktree")
	require.NoError(t, cmdStatusTestGit(t, repoDir, "worktree", "add", "-b", "topic", linked))
	return repoDir, linked
}

// captureStatusOutput reads what run prints to stdout and stderr through files,
// so output of any size cannot block it.
func captureStatusOutput(t *testing.T, run func() error) (string, string) {
	t.Helper()
	stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	require.NoError(t, err)
	defer func() { _ = stdout.Close() }()
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	defer func() { _ = stderr.Close() }()
	origStdout, origStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdout, stderr
	defer func() { os.Stdout, os.Stderr = origStdout, origStderr }()

	require.NoError(t, run())

	out, err := os.ReadFile(stdout.Name())
	require.NoError(t, err)
	errOut, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	return string(out), string(errOut)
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
				{Status: models.WorktreeStatusStaged},
				{Status: models.WorktreeStatusConflict},
			},
			want: statusSummary{Total: 6, Modified: 2, Staged: 1, Conflicted: 1, Clean: 1, Stale: 1},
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
	stale := models.WorktreeStatusStale
	statuses := []*models.WorktreeStatus{
		{Branch: "clean", Status: models.WorktreeStatusClean},
		{Branch: "edited", Status: models.WorktreeStatusModified, GitStatus: models.GitStatus{Modified: 1}},
		{Branch: "staged", Status: models.WorktreeStatusStaged, GitStatus: models.GitStatus{Staged: 1}},
		{Branch: "conflicted", Status: models.WorktreeStatusConflict, GitStatus: models.GitStatus{Conflicts: 1}},
		{Branch: "old-clean", Status: stale},
		{Branch: "old-added", Status: stale, GitStatus: models.GitStatus{Added: 1}},
		{Branch: "old-deleted", Status: stale, GitStatus: models.GitStatus{Deleted: 1}},
		{Branch: "old-untracked", Status: stale, GitStatus: models.GitStatus{Untracked: 1}},
		{Branch: "old-staged", Status: stale, GitStatus: models.GitStatus{Staged: 1}},
		{Branch: "old-conflicted", Status: stale, GitStatus: models.GitStatus{Conflicts: 1}},
		{Branch: "missing", Status: models.WorktreeStatusUnknown},
	}
	changed := []string{
		"edited", "staged", "conflicted",
		"old-added", "old-deleted", "old-untracked", "old-staged", "old-conflicted",
	}
	inactive := []string{
		"old-clean", "old-added", "old-deleted", "old-untracked", "old-staged", "old-conflicted",
	}

	for filter, want := range map[string][]string{
		"changed":    changed,
		"modified":   changed,
		"staged":     {"staged", "old-staged"},
		"conflicted": {"conflicted", "old-conflicted"},
		"conflict":   {"conflicted", "old-conflicted"},
		"up to date": {"clean"},
		"clean":      {"clean"},
		"inactive":   inactive,
		"stale":      inactive,
	} {
		t.Run(filter, func(t *testing.T) {
			require.NoError(t, validateStatusFilter(filter))
			var got []string
			for _, s := range filterStatuses(statuses, filter) {
				got = append(got, s.Branch)
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestFormatActivity(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name     string
		time     time.Time
		expected string
	}{
		{
			name:     "zero time",
			time:     time.Time{},
			expected: "unknown",
		},
		{
			name:     "just now",
			time:     now.Add(-30 * time.Second),
			expected: "just now",
		},
		{
			name:     "minutes ago",
			time:     now.Add(-5 * time.Minute),
			expected: "5 mins ago",
		},
		{
			name:     "1 minute ago",
			time:     now.Add(-1 * time.Minute),
			expected: "1 min ago",
		},
		{
			name:     "hours ago",
			time:     now.Add(-3 * time.Hour),
			expected: "3 hours ago",
		},
		{
			name:     "1 hour ago",
			time:     now.Add(-1 * time.Hour),
			expected: "1 hour ago",
		},
		{
			name:     "days ago",
			time:     now.Add(-2 * 24 * time.Hour),
			expected: "2 days ago",
		},
		{
			name:     "1 day ago",
			time:     now.Add(-1 * 24 * time.Hour),
			expected: "1 day ago",
		},
		{
			name:     "weeks ago",
			time:     now.Add(-14 * 24 * time.Hour),
			expected: "2 weeks ago",
		},
		{
			name:     "1 week ago",
			time:     now.Add(-7 * 24 * time.Hour),
			expected: "1 week ago",
		},
		{
			name:     "months ago",
			time:     now.Add(-60 * 24 * time.Hour),
			expected: "2 months ago",
		},
		{
			name:     "1 month ago",
			time:     now.Add(-30 * 24 * time.Hour),
			expected: "1 month ago",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatActivity(tt.time)
			if got != tt.expected {
				t.Errorf("formatActivity() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestFormatChanges(t *testing.T) {
	tests := []struct {
		name     string
		status   models.GitStatus
		expected string
	}{
		{
			name:     "no changes",
			status:   models.GitStatus{},
			expected: "-",
		},
		{
			name: "only added",
			status: models.GitStatus{
				Added: 5,
			},
			expected: "5 added",
		},
		{
			name: "only modified",
			status: models.GitStatus{
				Modified: 3,
			},
			expected: "3 modified",
		},
		{
			name: "only deleted",
			status: models.GitStatus{
				Deleted: 2,
			},
			expected: "2 deleted",
		},
		{
			name: "only untracked",
			status: models.GitStatus{
				Untracked: 4,
			},
			expected: "4 untracked",
		},
		{
			name:     "only staged",
			status:   models.GitStatus{Staged: 2},
			expected: "2 staged",
		},
		{
			name:     "only conflicted",
			status:   models.GitStatus{Conflicts: 1},
			expected: "1 conflicted",
		},
		{
			name: "mixed changes",
			status: models.GitStatus{
				Added:     5,
				Modified:  3,
				Deleted:   2,
				Untracked: 1,
			},
			expected: "5 added, 3 modified, 2 deleted, 1 untracked",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatChanges(tt.status)
			if got != tt.expected {
				t.Errorf("formatChanges() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestFormatAheadBehind(t *testing.T) {
	tests := []struct {
		name     string
		ahead    *int
		behind   *int
		expected string
	}{
		{
			name:     "not counted",
			expected: "unknown",
		},
		{
			name:     "no ahead or behind",
			ahead:    new(0),
			behind:   new(0),
			expected: "↑0 ↓0",
		},
		{
			name:     "ahead only",
			ahead:    new(5),
			behind:   new(0),
			expected: "↑5 ↓0",
		},
		{
			name:     "behind only",
			ahead:    new(0),
			behind:   new(3),
			expected: "↑0 ↓3",
		},
		{
			name:     "both ahead and behind",
			ahead:    new(2),
			behind:   new(4),
			expected: "↑2 ↓4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatAheadBehind(tt.ahead, tt.behind)
			if got != tt.expected {
				t.Errorf("formatAheadBehind() = %q, want %q", got, tt.expected)
			}
		})
	}
}
