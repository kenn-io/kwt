package cmd

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/prunepolicy"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

func runCmdUnreadableTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, string(out))
}

func TestPruneMergedHandlesRegisteredAndUnregisteredUnreadableWorktrees(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoRoot := filepath.Join(repoDir, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runCmdUnreadableTestGit(t, repoRoot, "init", "-b", "main")
	runCmdUnreadableTestGit(t, repoRoot, "config", "user.name", "Test")
	runCmdUnreadableTestGit(t, repoRoot, "config", "user.email", "test@example.com")
	runCmdUnreadableTestGit(t, repoRoot, "remote", "add", "origin", "https://github.com/acme/widget.git")
	runCmdUnreadableTestGit(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	healthy := filepath.Join(baseDir, "healthy")
	blockedRegistered := filepath.Join(baseDir, "blocked-registered")
	runCmdUnreadableTestGit(t, repoRoot, "worktree", "add", "-b", "healthy", healthy)
	runCmdUnreadableTestGit(t, repoRoot, "worktree", "add", "-b", "blocked", blockedRegistered)

	blockedDotGit := filepath.Join(blockedRegistered, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	cfg := &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
		Projects: []models.Project{{Name: "widget", Path: repoRoot, Repository: "github.com/acme/widget"}},
	}

	t.Run("registered unreadable sibling is retained as DoctorRequired while healthy sibling remains evaluable", func(t *testing.T) {
		candidates, err := defaultInspectPruneMergedCandidates(t.Context(), cfg, nil, nil)
		require.NoError(t, err)

		byPath := make(map[string]pruneMergedCandidate, len(candidates))
		for _, c := range candidates {
			byPath[filepath.FromSlash(c.Policy.Path)] = c
		}
		require.Contains(t, byPath, blockedRegistered)
		require.NotNil(t, byPath[blockedRegistered].InitialOutcome)
		assert.Equal(t, prunepolicy.DoctorRequired, byPath[blockedRegistered].InitialOutcome.Reason)

		require.Contains(t, byPath, healthy)
		assert.Nil(t, byPath[healthy].InitialOutcome)
	})

	t.Run("unregistered unreadable copy fails closed on healthy candidates", func(t *testing.T) {
		copiedDir := filepath.Join(baseDir, "copied-checkout")
		require.NoError(t, os.MkdirAll(copiedDir, 0o755))
		copiedDotGit := filepath.Join(copiedDir, ".git")
		healthyDotGitBytes, err := os.ReadFile(filepath.Join(healthy, ".git"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(copiedDotGit, healthyDotGitBytes, 0o600))
		require.NoError(t, os.Chmod(copiedDotGit, 0o000))
		t.Cleanup(func() { _ = os.Chmod(copiedDotGit, 0o600) })

		candidates, err := defaultInspectPruneMergedCandidates(t.Context(), cfg, nil, nil)
		require.NoError(t, err)

		byPath := make(map[string]pruneMergedCandidate, len(candidates))
		for _, c := range candidates {
			byPath[filepath.FromSlash(c.Policy.Path)] = c
		}
		require.Contains(t, byPath, healthy)
		require.NotNil(t, byPath[healthy].InitialOutcome, "unregistered unreadable copy could claim healthy's GitDir and must fail closed")
		assert.Equal(t, prunepolicy.DoctorRequired, byPath[healthy].InitialOutcome.Reason)
	})

	t.Run("unreadable scan root fails instead of returning empty global scan", func(t *testing.T) {
		lockedBase, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		lockedRoot := filepath.Join(lockedBase, "locked-worktrees")
		require.NoError(t, os.MkdirAll(lockedRoot, 0o755))
		require.NoError(t, os.Chmod(lockedRoot, 0o000))
		t.Cleanup(func() { _ = os.Chmod(lockedRoot, 0o755) })

		lockedCfg := &models.Config{
			Worktree: models.WorktreeConfig{BaseDir: lockedRoot},
			Projects: cfg.Projects,
		}
		_, err = defaultInspectPruneMergedCandidates(t.Context(), lockedCfg, nil, nil)
		require.Error(t, err)
	})
}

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
	runCmdUnreadableTestGit(t, repoRoot, "init", "-b", "main")
	runCmdUnreadableTestGit(t, repoRoot, "config", "user.name", "Test")
	runCmdUnreadableTestGit(t, repoRoot, "config", "user.email", "test@example.com")
	runCmdUnreadableTestGit(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	healthy := filepath.Join(baseDir, "healthy")
	blocked := filepath.Join(baseDir, "blocked")
	runCmdUnreadableTestGit(t, repoRoot, "worktree", "add", "-b", "healthy", healthy)
	runCmdUnreadableTestGit(t, repoRoot, "worktree", "add", "-b", "blocked", blocked)

	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	prevGlobal, prevNoFetch, prevJSON, prevCSV := statusGlobal, statusNoFetch, statusJSON, statusCSV
	statusGlobal, statusNoFetch, statusJSON, statusCSV = true, true, true, false
	t.Cleanup(func() {
		statusGlobal, statusNoFetch, statusJSON, statusCSV = prevGlobal, prevNoFetch, prevJSON, prevCSV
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

func TestInspectExpiredWorktreeRejectsUnreadableCheckout(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	dotGit := filepath.Join(dir, ".git")
	require.NoError(t, os.WriteFile(dotGit, []byte("gitdir: /repo/.git/worktrees/wt\n"), 0o600))
	require.NoError(t, os.Chmod(dotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(dotGit, 0o600) })

	_, err = inspectExpiredWorktree(t.Context(), git.NewWithContext(t.Context(), dir), dir)
	require.Error(t, err)
	var cond *shared.ConditionError
	require.ErrorAs(t, err, &cond)
	assert.Equal(t, shared.ReasonBacklinkChanged, cond.Reason)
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
