package cmd

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/pkg/models"
)

func TestCollectWorktreeStatusesRetainsHealthyAndUnknownOnUnreadableWorktree(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoRoot := filepath.Join(repoDir, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	cmdtest.GitWithoutConfig(t, repoRoot, "init", "-b", "main")
	cmdtest.GitWithoutConfig(t, repoRoot, "config", "user.name", "Test")
	cmdtest.GitWithoutConfig(t, repoRoot, "config", "user.email", "test@example.com")
	cmdtest.GitWithoutConfig(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	healthy := filepath.Join(baseDir, "healthy")
	blocked := filepath.Join(baseDir, "blocked")
	cmdtest.GitWithoutConfig(t, repoRoot, "worktree", "add", "-b", "healthy", healthy)
	cmdtest.GitWithoutConfig(t, repoRoot, "worktree", "add", "-b", "blocked", blocked)

	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	prevGlobal, prevJSON, prevCSV := statusGlobal, statusJSON, statusCSV
	statusGlobal, statusJSON, statusCSV = true, true, false
	t.Cleanup(func() {
		statusGlobal, statusJSON, statusCSV = prevGlobal, prevJSON, prevCSV
	})

	cfg := &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
		Projects: []models.Project{{Name: "repo", Path: repoRoot}},
	}
	// Capture stderr to prove unreadable warnings are emitted even in --json mode.
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = origStderr; _ = w.Close(); _ = r.Close() })
	type captureResult struct {
		data []byte
		err  error
	}
	captured := make(chan captureResult, 1)
	go func() { data, readErr := io.ReadAll(r); captured <- captureResult{data, readErr} }()

	statuses, err := collectWorktreeStatuses(t.Context(), cfg, nil)
	require.NoError(t, w.Close())
	os.Stderr = origStderr
	capture := <-captured
	require.NoError(t, capture.err)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	assert.Contains(t, string(capture.data), "warning: status unavailable")

	byPath := make(map[string]*models.WorktreeStatus, len(statuses))
	for _, st := range statuses {
		byPath[filepath.FromSlash(st.Path)] = st
	}
	require.Contains(t, byPath, healthy)
	assert.Equal(t, models.WorktreeStatusClean, byPath[healthy].Status)
	require.Contains(t, byPath, blocked)
	assert.Equal(t, models.WorktreeStatusUnknown, byPath[blocked].Status)
}

func TestUnreadableFieldsPropagateThroughListAndTUIBackend(t *testing.T) {
	entry := kwt.Entry{
		Path:             "/work/blocked",
		Branch:           "blocked",
		Unreadable:       true,
		UnreadableReason: "permission denied",
	}

	wt := listedWorktree(entry)
	assert.True(t, wt.Unreadable)
	assert.Equal(t, "permission denied", wt.UnreadableReason)

	dash := dashboardInventoryEntry(entry, "")
	assert.True(t, dash.Unreadable)
	assert.Equal(t, "permission denied", dash.UnreadableReason)

	statuses, warnings, err := collectTUIStatuses(t.Context(), t.TempDir(), []*discovery.GlobalWorktreeEntry{dash}, nil)
	require.NoError(t, err)
	require.Contains(t, statuses, "/work/blocked")
	assert.Equal(t, models.WorktreeStatusUnknown, statuses["/work/blocked"].Status)
	require.NotEmpty(t, warnings)
	assert.Contains(t, warnings[0], "permission denied")
}
