package discovery

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
)

func runDiscoveryTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, string(out))
	return strings.TrimSpace(string(out))
}

func discoveryResolvedTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	return resolved
}

func TestDiscoverGlobalWorktreesSurfacesUnreadableAndKeepsFallbackReadOnly(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}
	baseDir := discoveryResolvedTempDir(t)
	projectRoot := filepath.Join(discoveryResolvedTempDir(t), "project-a")
	unrelatedProject := filepath.Join(discoveryResolvedTempDir(t), "project-unrelated")
	lockedProject := filepath.Join(discoveryResolvedTempDir(t), "project-locked")

	unreadableProject := filepath.Join(discoveryResolvedTempDir(t), "project-unreadable")

	for _, dir := range []string{projectRoot, unrelatedProject, lockedProject, unreadableProject} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		runDiscoveryTestGit(t, dir, "init", "-b", "main")
		runDiscoveryTestGit(t, dir, "config", "user.name", "Test")
		runDiscoveryTestGit(t, dir, "config", "user.email", "test@example.com")
		runDiscoveryTestGit(t, dir, "commit", "--allow-empty", "-m", "init")
	}

	healthyWT := filepath.Join(baseDir, "healthy")
	blockedWT := filepath.Join(baseDir, "blocked")
	runDiscoveryTestGit(t, projectRoot, "worktree", "add", "-b", "healthy", healthyWT)
	runDiscoveryTestGit(t, projectRoot, "worktree", "add", "-b", "blocked", blockedWT)

	// Make blockedWT/.git unreadable so discovery cannot read its backlink.
	blockedDotGit := filepath.Join(blockedWT, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	// Also place an unregistered unreadable worktree in baseDir so fallback configured
	// project lookups run, AND hold kwt-worktree.lock on lockedProject.
	orphanUnreadable := filepath.Join(baseDir, "orphan-unreadable")
	require.NoError(t, os.MkdirAll(orphanUnreadable, 0o755))
	orphanDotGit := filepath.Join(orphanUnreadable, ".git")
	require.NoError(t, os.WriteFile(orphanDotGit, []byte("gitdir: /nonexistent/.git/worktrees/orphan\n"), 0o600))
	require.NoError(t, os.Chmod(orphanDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(orphanDotGit, 0o600) })

	// A readable worktree stays visible when its repository cannot be read.
	unreachableWT := filepath.Join(baseDir, "unreachable")
	runDiscoveryTestGit(t, unreadableProject, "worktree", "add", "-b", "unreachable", unreachableWT)
	require.NoError(t, os.Chmod(unreadableProject, 0o000))
	t.Cleanup(func() { _ = os.Chmod(unreadableProject, 0o755) })

	lock := flock.New(filepath.Join(lockedProject, ".git", "kwt-worktree.lock"), flock.SetPermissions(0o600))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { _ = lock.Unlock() })

	projects := []models.Project{
		{Name: "project-a", Path: projectRoot},
		{Name: "unrelated", Path: unrelatedProject},
		{Name: "locked", Path: lockedProject},
	}

	entries, err := DiscoverGlobalWorktreesContext(t.Context(), baseDir, projects)
	require.NoError(t, err)

	byPath := make(map[string]*GlobalWorktreeEntry, len(entries))
	for _, entry := range entries {
		byPath[filepath.FromSlash(entry.Path)] = entry
	}

	// Healthy worktree is discovered normally even though lockedProject was locked.
	require.Contains(t, byPath, healthyWT)
	assert.False(t, byPath[healthyWT].Unreadable)
	assert.Equal(t, "healthy", byPath[healthyWT].Branch)

	// Blocked worktree is surfaced as unreadable with its branch from repo snapshot.
	require.Contains(t, byPath, blockedWT)
	assert.True(t, byPath[blockedWT].Unreadable)
	assert.NotEmpty(t, byPath[blockedWT].UnreadableReason)
	assert.Equal(t, "blocked", byPath[blockedWT].Branch)

	// Unregistered unreadable worktree is surfaced as unreadable too.
	require.Contains(t, byPath, orphanUnreadable)
	assert.True(t, byPath[orphanUnreadable].Unreadable)
	assert.NotEmpty(t, byPath[orphanUnreadable].UnreadableReason)

	require.Contains(t, byPath, unreachableWT)
	assert.True(t, byPath[unreachableWT].Unreadable)
	assert.NotEmpty(t, byPath[unreachableWT].UnreadableReason)

	// Unrelated configured project was inspected read-only: no kwt-generation written!
	assert.NoFileExists(t, filepath.Join(unrelatedProject, ".git", "kwt-generation"))
}

func TestDiscoverGlobalWorktreesSurvivesBareContainerWithUnreadableMain(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}
	origin := filepath.Join(discoveryResolvedTempDir(t), "origin")
	require.NoError(t, os.MkdirAll(origin, 0o755))
	runDiscoveryTestGit(t, origin, "init", "-b", "main")
	runDiscoveryTestGit(t, origin, "config", "user.name", "Test")
	runDiscoveryTestGit(t, origin, "config", "user.email", "test@example.com")
	runDiscoveryTestGit(t, origin, "commit", "--allow-empty", "-m", "init")

	baseDir := discoveryResolvedTempDir(t)
	container := filepath.Join(baseDir, "repo-container")
	bare := filepath.Join(container, ".bare")
	mainWT := filepath.Join(container, "main")
	linkedWT := filepath.Join(container, "feature")
	require.NoError(t, os.MkdirAll(container, 0o755))
	runDiscoveryTestGit(t, origin, "clone", "--bare", origin, bare)
	runDiscoveryTestGit(t, bare, "worktree", "add", mainWT, "main")
	runDiscoveryTestGit(t, bare, "worktree", "add", "-b", "feature", linkedWT)

	mainDotGit := filepath.Join(mainWT, ".git")
	require.NoError(t, os.Chmod(mainDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(mainDotGit, 0o600) })

	entries, err := DiscoverGlobalWorktreesContext(t.Context(), baseDir, nil)
	require.NoError(t, err)

	byPath := make(map[string]*GlobalWorktreeEntry, len(entries))
	for _, entry := range entries {
		byPath[filepath.FromSlash(entry.Path)] = entry
	}
	require.Contains(t, byPath, linkedWT)
	assert.False(t, byPath[linkedWT].Unreadable)
	assert.Equal(t, "feature", byPath[linkedWT].Branch)
	require.Contains(t, byPath, mainWT)
	assert.True(t, byPath[mainWT].Unreadable)
}

func TestScanGlobalWorktreePathsRejectsUnreadableScanRoot(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}

	t.Run("absent base directory remains empty", func(t *testing.T) {
		absent := filepath.Join(t.TempDir(), "does-not-exist")
		scan, err := ScanGlobalWorktreePathsContext(t.Context(), absent)
		require.NoError(t, err)
		assert.Empty(t, scan.Paths)
		assert.Empty(t, scan.Unreadable)
	})

	t.Run("unreadable base directory fails instead of returning empty", func(t *testing.T) {
		unreadableBase := filepath.Join(discoveryResolvedTempDir(t), "locked-root")
		require.NoError(t, os.MkdirAll(unreadableBase, 0o755))
		require.NoError(t, os.Chmod(unreadableBase, 0o000))
		t.Cleanup(func() { _ = os.Chmod(unreadableBase, 0o755) })

		_, err := ScanGlobalWorktreePathsContext(t.Context(), unreadableBase)
		require.Error(t, err)
	})
}

func TestFindGlobalWorktreePathsContinuesPastMalformedGitFile(t *testing.T) {
	baseDir := discoveryResolvedTempDir(t)
	parent := filepath.Join(baseDir, "wrapper")
	nestedRepo := filepath.Join(parent, "nested-repo")
	require.NoError(t, os.MkdirAll(nestedRepo, 0o755))
	// Plant a malformed .git file on the parent directory.
	require.NoError(t, os.WriteFile(filepath.Join(parent, ".git"), []byte("not-a-gitdir\n"), 0o600))
	runDiscoveryTestGit(t, nestedRepo, "init", "-b", "main")
	runDiscoveryTestGit(t, nestedRepo, "config", "user.name", "Test")
	runDiscoveryTestGit(t, nestedRepo, "config", "user.email", "test@example.com")
	runDiscoveryTestGit(t, nestedRepo, "commit", "--allow-empty", "-m", "init")

	paths, err := FindGlobalWorktreePaths(baseDir)
	require.NoError(t, err)
	assert.Contains(t, paths, nestedRepo)
}

func TestScanGlobalWorktreePathsRejectsMalformedGitFileAndDanglingSymlink(t *testing.T) {
	t.Run("rejects malformed .git file", func(t *testing.T) {
		baseDir := discoveryResolvedTempDir(t)
		badDir := filepath.Join(baseDir, "malformed")
		require.NoError(t, os.MkdirAll(badDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(badDir, ".git"), []byte("not-a-gitdir\n"), 0o600))

		_, err := ScanGlobalWorktreePathsContext(t.Context(), baseDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid linked worktree metadata")
	})

	t.Run("rejects dangling .git symlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("dangling symlink test requires POSIX symlinks")
		}
		baseDir := discoveryResolvedTempDir(t)
		badDir := filepath.Join(baseDir, "dangling")
		require.NoError(t, os.MkdirAll(badDir, 0o755))
		require.NoError(t, os.Symlink(filepath.Join(baseDir, "missing-target"), filepath.Join(badDir, ".git")))

		_, err := ScanGlobalWorktreePathsContext(t.Context(), baseDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inspect worktree metadata")
	})

	t.Run("separates permission-denied .git file into Unreadable alongside healthy sibling", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 000 permission test requires non-root POSIX")
		}
		projectRoot := filepath.Join(discoveryResolvedTempDir(t), "project")
		require.NoError(t, os.MkdirAll(projectRoot, 0o755))
		runDiscoveryTestGit(t, projectRoot, "init", "-b", "main")
		runDiscoveryTestGit(t, projectRoot, "config", "user.name", "Test")
		runDiscoveryTestGit(t, projectRoot, "config", "user.email", "test@example.com")
		runDiscoveryTestGit(t, projectRoot, "commit", "--allow-empty", "-m", "init")

		baseDir := discoveryResolvedTempDir(t)
		healthy := filepath.Join(baseDir, "healthy")
		blocked := filepath.Join(baseDir, "blocked")
		runDiscoveryTestGit(t, projectRoot, "worktree", "add", "-b", "healthy", healthy)
		runDiscoveryTestGit(t, projectRoot, "worktree", "add", "-b", "blocked", blocked)

		blockedDotGit := filepath.Join(blocked, ".git")
		require.NoError(t, os.Chmod(blockedDotGit, 0o000))
		t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

		scan, err := ScanGlobalWorktreePathsContext(t.Context(), baseDir)
		require.NoError(t, err)
		assert.Contains(t, scan.Paths, healthy)
		require.Len(t, scan.Unreadable, 1)
		assert.Equal(t, blocked, scan.Unreadable[0].Path)
	})
}
