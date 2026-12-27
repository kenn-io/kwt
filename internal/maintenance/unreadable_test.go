package maintenance

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/pkg/models"
)

func runMaintenanceGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, string(out))
}

func TestInspectorSkipsGitInsideUnreadableWorktreeAndPreservesRegistryRecord(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("PATH git shim + chmod 000 test requires non-root POSIX")
	}
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoRoot = filepath.Join(repoRoot, "repo")
	require.NoError(t, os.MkdirAll(repoRoot, 0o755))
	runMaintenanceGit(t, repoRoot, "init", "-b", "main")
	runMaintenanceGit(t, repoRoot, "config", "user.name", "Test")
	runMaintenanceGit(t, repoRoot, "config", "user.email", "test@example.com")
	runMaintenanceGit(t, repoRoot, "remote", "add", "origin", "https://github.com/acme/widget.git")
	runMaintenanceGit(t, repoRoot, "commit", "--allow-empty", "-m", "init")

	healthy := filepath.Join(baseDir, "healthy")
	blocked := filepath.Join(baseDir, "blocked")
	runMaintenanceGit(t, repoRoot, "worktree", "add", "-b", "healthy", healthy)
	runMaintenanceGit(t, repoRoot, "worktree", "add", "-b", "blocked", blocked)

	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	// Install a PATH git wrapper that records every working directory where git is invoked.
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shimDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "git-cwds.log")
	shimScript := "#!/bin/sh\npwd -P >> " + logFile + "\nexec " + realGit + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shimDir, "git"), []byte(shimScript), 0o755))
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	cfg := &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
		Projects: []models.Project{{Name: "widget", Path: repoRoot, Repository: "github.com/acme/widget"}},
	}
	entries := []*registry.WorktreeEntry{
		{Path: blocked, Branch: "blocked", Repository: "github.com/acme/widget"},
	}

	inspector := NewInspector(cfg, entries, nil)
	report, err := inspector.Inspect(t.Context())
	require.NoError(t, err)

	// Verify via the PATH git shim that git ran in healthy, and NEVER ran in blocked.
	logBytes, err := os.ReadFile(logFile)
	require.NoError(t, err)
	invocations := strings.Split(strings.TrimSpace(string(logBytes)), "\n")
	assert.Contains(t, invocations, healthy, "expected git to run in healthy worktree")
	assert.NotContains(t, invocations, blocked, "git must never be invoked in unreadable worktree")

	// Verify blocked is reported as ProjectUnreachable (not fixable) and NOT StaleRegistryEntry / UnverifiedRegistryEntry.
	foundUnreachable := false
	for _, repo := range report.Repositories {
		for _, finding := range repo.Findings {
			if pathKey(finding.Path) != pathKey(blocked) {
				continue
			}
			assert.NotEqual(t, StaleRegistryEntry, finding.Code)
			assert.NotEqual(t, UnverifiedRegistryEntry, finding.Code)
			assert.NotEqual(t, MissingWorktreeDirectory, finding.Code)
			if finding.Code == ProjectUnreachable {
				foundUnreachable = true
				assert.False(t, finding.Fixable)
			}
		}
	}
	assert.True(t, foundUnreachable, "expected ProjectUnreachable finding for unreadable worktree")
}

func TestInspectorHandlesBareContainerWithUnreadableMain(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root POSIX")
	}
	originDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	origin := filepath.Join(originDir, "origin")
	require.NoError(t, os.MkdirAll(origin, 0o755))
	runMaintenanceGit(t, origin, "init", "-b", "main")
	runMaintenanceGit(t, origin, "config", "user.name", "Test")
	runMaintenanceGit(t, origin, "config", "user.email", "test@example.com")
	runMaintenanceGit(t, origin, "commit", "--allow-empty", "-m", "init")

	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	container := filepath.Join(baseDir, "repo-container")
	bare := filepath.Join(container, ".bare")
	mainWT := filepath.Join(container, "main")
	linkedWT := filepath.Join(container, "feature")
	require.NoError(t, os.MkdirAll(container, 0o755))
	runMaintenanceGit(t, origin, "clone", "--bare", origin, bare)
	runMaintenanceGit(t, bare, "worktree", "add", mainWT, "main")
	runMaintenanceGit(t, bare, "worktree", "add", "-b", "feature", linkedWT)

	mainDotGit := filepath.Join(mainWT, ".git")
	require.NoError(t, os.Chmod(mainDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(mainDotGit, 0o600) })

	cfg := &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
	}
	inspector := NewInspector(cfg, nil, nil)
	report, err := inspector.Inspect(t.Context())
	require.NoError(t, err)

	foundRepo := false
	foundHealthyLinked := false
	foundMainUnreachable := false
	for _, repo := range report.Repositories {
		if repo.CommonDir == "" {
			continue
		}
		foundRepo = true
		for _, wt := range repo.Worktrees {
			if pathKey(wt.Path) == pathKey(linkedWT) {
				foundHealthyLinked = !wt.Unreadable
			}
		}
		for _, finding := range repo.Findings {
			if finding.Code == ProjectUnreachable {
				assert.NotEqual(t, pathKey(linkedWT), pathKey(finding.Path), "healthy linked worktree must not be reported unreachable")
				if pathKey(finding.Path) == pathKey(mainWT) {
					foundMainUnreachable = true
				}
			}
		}
	}
	assert.True(t, foundRepo, "expected repository report for .bare container via healthy linked worktree")
	assert.True(t, foundHealthyLinked, "expected healthy linked worktree to remain readable in repository report")
	assert.True(t, foundMainUnreachable, "expected unreadable main worktree to be reported as ProjectUnreachable")
}

func TestInspectorReportsMalformedGlobalGitFile(t *testing.T) {
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	badDir := filepath.Join(baseDir, "malformed")
	require.NoError(t, os.MkdirAll(badDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(badDir, ".git"), []byte("not-a-gitdir\n"), 0o600))

	cfg := &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
	}
	inspector := NewInspector(cfg, nil, nil)
	report, err := inspector.Inspect(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []FindingCode{ProjectUnreachable}, findingCodes(report))
}
