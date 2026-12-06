package discovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func TestDiscoverGlobalWorktreesContextCancelsBlockedRepositorySnapshot(t *testing.T) {
	repo := NewTestRepository(t)
	lock := flock.New(filepath.Join(repo.Path, ".git", "kwt-worktree.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { _ = lock.Unlock() })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := DiscoverGlobalWorktreesContext(ctx, repo.Path, nil)
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(2 * time.Second):
		t.Fatal("global discovery did not stop after its context expired")
	}
}

func TestDiscoverGlobalWorktreesContextStopsFilesystemTraversal(t *testing.T) {
	baseDirectory := t.TempDir()
	info, err := os.Stat(baseDirectory)
	require.NoError(t, err)
	originalWalk := walkGlobalWorktreePaths
	t.Cleanup(func() { walkGlobalWorktreePaths = originalWalk })
	ctx, cancel := context.WithCancel(t.Context())
	walkGlobalWorktreePaths = func(
		root string,
		visit filepath.WalkFunc,
	) error {
		cancel()
		return visit(root, info, nil)
	}

	_, err = DiscoverGlobalWorktreesContext(ctx, baseDirectory, nil)

	require.ErrorIs(t, err, context.Canceled)
}

var (
	discoveryRepoTemplateMu  sync.Mutex
	discoveryRepoTemplateDir string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if discoveryRepoTemplateDir != "" {
		_ = os.RemoveAll(discoveryRepoTemplateDir)
	}
	os.Exit(code)
}

func ensureDiscoveryRepoTemplate(t *testing.T) string {
	t.Helper()
	discoveryRepoTemplateMu.Lock()
	defer discoveryRepoTemplateMu.Unlock()
	if discoveryRepoTemplateDir != "" {
		return discoveryRepoTemplateDir
	}
	dir, err := os.MkdirTemp("", "kwt-internal-discovery-template-")
	require.NoError(t, err)
	repo := &TestRepository{Path: dir}
	require.NoError(t, repo.run("init", "-b", "main"))
	// Keep background maintenance from changing files while tests copy this repository.
	require.NoError(t, repo.run("config", "maintenance.auto", "false"))
	require.NoError(t, repo.run("config", "user.name", "Test User"))
	require.NoError(t, repo.run("config", "user.email", "test@example.com"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test Repository\n"), 0o644))
	require.NoError(t, repo.run("add", "."))
	require.NoError(t, repo.run("commit", "-m", "Initial commit"))
	discoveryRepoTemplateDir = dir
	return dir
}

// TestRepository creates a test git repository (copy from git package for testing)
type TestRepository struct {
	Path string
}

// NewTestRepository creates a new test repository
func NewTestRepository(t *testing.T) *TestRepository {
	t.Helper()

	tmpDir := t.TempDir()
	repo := &TestRepository{Path: tmpDir}

	// Set environment variables for git if needed in CI
	t.Setenv("GIT_AUTHOR_NAME", "Test User")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "Test User")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.com")

	require.NoError(t, os.CopyFS(tmpDir, os.DirFS(ensureDiscoveryRepoTemplate(t))))
	return repo
}

// run executes a git command in the test repository
func (r *TestRepository) run(args ...string) error {
	g := git.New(r.Path)
	_, err := g.RunCommand(args...)
	return err
}

// CreateBranch creates a new branch in the test repository
func (r *TestRepository) CreateBranch(t *testing.T, name string) {
	t.Helper()
	if err := r.run("checkout", "-b", name); err != nil {
		t.Fatalf("Failed to create branch %s: %v", name, err)
	}
}

// CreateWorktree creates a worktree in the test repository
func (r *TestRepository) CreateWorktree(t *testing.T, path, branch string) {
	t.Helper()
	// First check if branch exists in current worktree, if so switch away
	currentBranch, _ := r.getCurrentBranch()
	if currentBranch == branch {
		// Try to switch to main branch first
		if err := r.run("checkout", "main"); err != nil {
			// If main doesn't exist or we're already on it, create a temporary branch
			if err := r.run("checkout", "-b", "temp-branch-"+branch); err != nil {
				t.Fatalf("Failed to switch away from branch: %v", err)
			}
		}
	}

	if err := r.run("worktree", "add", path, branch); err != nil {
		t.Fatalf("Failed to create worktree: %v", err)
	}
}

func (r *TestRepository) getCurrentBranch() (string, error) {
	g := git.New(r.Path)
	output, err := g.RunCommand("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(output), nil
}

// AddRemote adds a remote to the repository
func (r *TestRepository) AddRemote(t *testing.T, name, url string) {
	t.Helper()
	if err := r.run("remote", "add", name, url); err != nil {
		t.Fatalf("Failed to add remote %s: %v", name, err)
	}
}

func TestDiscoverGlobalWorktrees_EmptyBaseDir(t *testing.T) {
	entries, err := DiscoverGlobalWorktrees("", nil)
	if err == nil {
		t.Error("Expected error for empty base directory")
	}
	if entries != nil {
		t.Error("Expected nil entries for empty base directory")
	}
}

func TestDiscoverGlobalWorktrees_NonExistentBaseDir(t *testing.T) {
	entries, err := DiscoverGlobalWorktrees("/nonexistent/path", nil)
	if err != nil {
		t.Errorf("Unexpected error for non-existent directory: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("Expected empty entries for non-existent directory, got %d", len(entries))
	}
}

func TestDiscoverGlobalWorktrees_NoWorktrees(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a directory with no git repositories
	subDir := filepath.Join(tmpDir, "not-a-repo")
	err := os.MkdirAll(subDir, 0755)
	if err != nil {
		t.Fatalf("Failed to create test directory: %v", err)
	}

	entries, err := DiscoverGlobalWorktrees(tmpDir, nil)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("Expected no entries, got %d", len(entries))
	}
}

func TestFindGlobalWorktreePathsReturnsGitFilesWithoutSnapshotting(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo")
	repo := initRepoAt(t, repoDir, "https://github.com/acme/widget.git")
	repo.CreateBranch(t, "raw-topic")
	worktreePath := filepath.Join(baseDir, "raw-topic")
	repo.CreateWorktree(t, worktreePath, "raw-topic")
	gitFile, err := os.ReadFile(filepath.Join(worktreePath, ".git"))
	if err != nil {
		t.Fatalf("read linked .git file: %v", err)
	}
	adminDir := strings.TrimSpace(strings.TrimPrefix(string(gitFile), "gitdir: "))
	if !filepath.IsAbs(adminDir) {
		adminDir = filepath.Join(worktreePath, adminDir)
	}
	generationPath := filepath.Join(adminDir, "kwt-generation")
	if _, err := os.Stat(generationPath); !os.IsNotExist(err) {
		t.Fatalf("generation exists before discovery: %v", err)
	}

	paths, err := FindGlobalWorktreePaths(baseDir)
	if err != nil {
		t.Fatalf("FindGlobalWorktreePaths() error = %v", err)
	}
	if !slices.ContainsFunc(paths, func(path string) bool {
		return utils.PathKey(path) == utils.PathKey(worktreePath)
	}) {
		t.Fatalf("FindGlobalWorktreePaths() = %v, want %s", paths, worktreePath)
	}
	if _, err := os.Stat(generationPath); !os.IsNotExist(err) {
		t.Fatalf("generation created by read-only discovery: %v", err)
	}
}

func TestFindGlobalWorktreePathsStrictTraversesSymlinkedBaseDirectory(t *testing.T) {
	realBase := t.TempDir()
	repoDir := filepath.Join(realBase, "repo")
	repo := initRepoAt(t, repoDir, "https://github.com/acme/widget.git")
	repo.CreateBranch(t, "linked-base")
	worktreePath := filepath.Join(realBase, "linked-base")
	repo.CreateWorktree(t, worktreePath, "linked-base")

	aliasBase := filepath.Join(t.TempDir(), "worktrees")
	require.NoError(t, os.Symlink(realBase, aliasBase))

	paths, err := FindGlobalWorktreePathsStrict(aliasBase)

	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(paths, func(path string) bool {
		return utils.PathKey(path) == utils.PathKey(worktreePath)
	}), "FindGlobalWorktreePathsStrict() = %v, want %s", paths, worktreePath)
}

func TestFindGlobalWorktreePathsStrictIncludesRepositoryUnderModulesDirectory(
	t *testing.T,
) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(t.TempDir(), "modules", "widget")
	repo := initRepoAt(t, repoDir, "https://github.com/acme/widget.git")
	repo.CreateBranch(t, "topic")
	worktreePath := filepath.Join(baseDir, "topic")
	repo.CreateWorktree(t, worktreePath, "topic")

	paths, err := FindGlobalWorktreePathsStrict(baseDir)

	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(paths, func(path string) bool {
		return utils.PathKey(path) == utils.PathKey(worktreePath)
	}), "FindGlobalWorktreePathsStrict() = %v, want %s", paths, worktreePath)
}

func TestFindGlobalWorktreePathsStrictRejectsDanglingBaseDirectorySymlink(
	t *testing.T,
) {
	aliasBase := filepath.Join(t.TempDir(), "worktrees")
	missingTarget := filepath.Join(t.TempDir(), "missing-worktrees")
	if err := os.Symlink(missingTarget, aliasBase); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("create symlink: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}

	paths, err := FindGlobalWorktreePathsStrict(aliasBase)

	require.Nil(t, paths)
	require.ErrorContains(t, err, "resolve base directory")
}

func TestFindGlobalWorktreePathsStrictRejectsDanglingGitSymlink(t *testing.T) {
	baseDir := t.TempDir()
	candidatePath := filepath.Join(baseDir, "candidate")
	require.NoError(t, os.Mkdir(candidatePath, 0o755))
	gitPath := filepath.Join(candidatePath, ".git")
	missingTarget := filepath.Join(t.TempDir(), "missing-admin")
	if err := os.Symlink(missingTarget, gitPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("create symlink: %v", err)
		}
		t.Fatalf("create symlink: %v", err)
	}

	paths, err := FindGlobalWorktreePathsStrict(baseDir)

	require.Nil(t, paths)
	require.ErrorContains(t, err, "inspect worktree metadata")
}

func TestFindGlobalWorktreePathsStrictReturnsTraversalError(t *testing.T) {
	wantErr := errors.New("permission denied")
	oldWalk := walkGlobalWorktreePaths
	t.Cleanup(func() { walkGlobalWorktreePaths = oldWalk })
	walkGlobalWorktreePaths = func(root string, walkFn filepath.WalkFunc) error {
		return walkFn(filepath.Join(root, "blocked"), nil, wantErr)
	}

	paths, err := FindGlobalWorktreePathsStrict(t.TempDir())

	if paths != nil {
		t.Fatalf("FindGlobalWorktreePathsStrict() paths = %v, want nil", paths)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("FindGlobalWorktreePathsStrict() error = %v, want %v", err, wantErr)
	}
}

func TestFindGlobalWorktreePathsStrictReturnsGitStatError(t *testing.T) {
	baseDir := t.TempDir()
	candidatePath := filepath.Join(baseDir, "candidate")
	if err := os.Mkdir(candidatePath, 0o755); err != nil {
		t.Fatalf("create candidate: %v", err)
	}
	wantErr := errors.New("git stat denied")
	oldStat := statGlobalWorktreeGit
	t.Cleanup(func() { statGlobalWorktreeGit = oldStat })
	statGlobalWorktreeGit = func(path string) (os.FileInfo, error) {
		if path == filepath.Join(candidatePath, ".git") {
			return nil, wantErr
		}
		return os.Stat(path)
	}

	paths, err := FindGlobalWorktreePathsStrict(baseDir)

	if paths != nil {
		t.Fatalf("FindGlobalWorktreePathsStrict() paths = %v, want nil", paths)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("FindGlobalWorktreePathsStrict() error = %v, want %v", err, wantErr)
	}
}

func TestFindGlobalWorktreePathsStrictReturnsGitReadError(t *testing.T) {
	baseDir := t.TempDir()
	candidatePath := filepath.Join(baseDir, "candidate")
	if err := os.Mkdir(candidatePath, 0o755); err != nil {
		t.Fatalf("create candidate: %v", err)
	}
	gitPath := filepath.Join(candidatePath, ".git")
	if err := os.WriteFile(gitPath, []byte("gitdir: /repo/.git/worktrees/candidate\n"), 0o644); err != nil {
		t.Fatalf("write .git file: %v", err)
	}
	wantErr := errors.New("git read denied")
	oldRead := readGlobalWorktreeGit
	t.Cleanup(func() { readGlobalWorktreeGit = oldRead })
	readGlobalWorktreeGit = func(path string) ([]byte, error) {
		if path == gitPath {
			return nil, wantErr
		}
		return os.ReadFile(path)
	}

	paths, err := FindGlobalWorktreePathsStrict(baseDir)

	if paths != nil {
		t.Fatalf("FindGlobalWorktreePathsStrict() paths = %v, want nil", paths)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("FindGlobalWorktreePathsStrict() error = %v, want %v", err, wantErr)
	}
}

func TestFindGlobalWorktreePathsStrictReturnsMalformedGitFileError(t *testing.T) {
	baseDir := t.TempDir()
	candidatePath := filepath.Join(baseDir, "candidate")
	if err := os.Mkdir(candidatePath, 0o755); err != nil {
		t.Fatalf("create candidate: %v", err)
	}
	gitPath := filepath.Join(candidatePath, ".git")
	if err := os.WriteFile(gitPath, []byte("not a gitdir\n"), 0o644); err != nil {
		t.Fatalf("write malformed .git file: %v", err)
	}

	paths, err := FindGlobalWorktreePathsStrict(baseDir)

	if paths != nil {
		t.Fatalf("FindGlobalWorktreePathsStrict() paths = %v, want nil", paths)
	}
	if err == nil || !strings.Contains(err.Error(), "invalid linked worktree metadata") {
		t.Fatalf("FindGlobalWorktreePathsStrict() error = %v, want malformed metadata error", err)
	}
}

// initRepoAt creates and initializes a git repository at the given directory
// with an initial commit and a remote.
func initRepoAt(t *testing.T, dir, remoteURL string) *TestRepository {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("Failed to create repo directory: %v", err)
	}
	repo := &TestRepository{Path: dir}
	if err := repo.run("init", "-b", "main"); err != nil {
		t.Fatalf("Failed to init: %v", err)
	}
	if err := repo.run("config", "user.name", "Test"); err != nil {
		t.Fatalf("Failed to set user.name: %v", err)
	}
	if err := repo.run("config", "user.email", "test@test.com"); err != nil {
		t.Fatalf("Failed to set user.email: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test\n"), 0644); err != nil {
		t.Fatalf("Failed to write file: %v", err)
	}
	if err := repo.run("add", "."); err != nil {
		t.Fatalf("Failed to add: %v", err)
	}
	if err := repo.run("commit", "-m", "init"); err != nil {
		t.Fatalf("Failed to commit: %v", err)
	}
	repo.AddRemote(t, "origin", remoteURL)
	return repo
}

func initLocalRepoAt(t *testing.T, dir string) *TestRepository {
	t.Helper()
	repo := initRepoAt(t, dir, "https://example.com/temp/repo.git")
	if err := repo.run("remote", "remove", "origin"); err != nil {
		t.Fatalf("Failed to remove origin: %v", err)
	}
	return repo
}

func TestDiscoverGlobalWorktrees_IncludesMainWorktree(t *testing.T) {
	baseDir := t.TempDir()

	repoDir := filepath.Join(baseDir, "github.com", "user", "repo", "main")
	initRepoAt(t, repoDir, "https://github.com/user/repo.git")

	entries, err := DiscoverGlobalWorktrees(baseDir, nil)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if len(entries) != 1 {
		t.Fatalf("Expected 1 entry, got %d", len(entries))
	}

	if !entries[0].IsMain {
		t.Error("Expected entry to be marked as main worktree")
	}
	if entries[0].Branch != "main" {
		t.Errorf("Expected branch 'main', got '%s'", entries[0].Branch)
	}
}

func TestDiscoverGlobalWorktrees_IncludesLocalOnlyMainWorktree(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "local", "service")
	initLocalRepoAt(t, repoDir)

	entries, err := DiscoverGlobalWorktrees(baseDir, nil)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if len(entries) != 1 {
		t.Fatalf("Expected 1 entry, got %d", len(entries))
	}
	entry := entries[0]
	if !entry.IsMain {
		t.Error("Expected entry to be marked as main worktree")
	}
	if entry.RepositoryURL != "" {
		t.Errorf("Expected no repository URL, got %q", entry.RepositoryURL)
	}
	if entry.RepositoryInfo == nil {
		t.Fatal("Expected fallback repository info")
	}
	if entry.RepositoryInfo.Repository != "service" {
		t.Errorf("Expected fallback repository name service, got %q", entry.RepositoryInfo.Repository)
	}
	// Discovery routes through the single canonical resolver, so a no-remote
	// repository gets the same "local/..." identity that kwt list and project
	// registration report, keeping the JSON surfaces joinable.
	wantInfo, err := worktree.RepositoryInfoFromLocalPath(repoDir)
	if err != nil {
		t.Fatalf("building expected local identity: %v", err)
	}
	if entry.RepositoryInfo.FullPath != wantInfo.FullPath {
		t.Errorf("Expected fallback full path %q, got %q", wantInfo.FullPath, entry.RepositoryInfo.FullPath)
	}
}

// TestDiscoverGlobalWorktrees_RegisteredIdentityWinsForForkOrigin pins the
// registered-identity precedence on the discovery surface: a repository whose
// origin is a fork but whose main path is registered as a project with a
// canonical upstream identity reports the REGISTERED identity (matching the
// registry-backed projects surface and the session names other paths derive),
// while the raw origin URL is still carried alongside.
func TestDiscoverGlobalWorktrees_RegisteredIdentityWinsForForkOrigin(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "github.com", "fork", "repo", "main")
	repo := initRepoAt(t, repoDir, "https://github.com/fork/repo.git")

	repo.CreateBranch(t, "feature")
	worktreePath := filepath.Join(baseDir, "github.com", "fork", "repo", "feature")
	repo.CreateWorktree(t, worktreePath, "feature")

	projects := []models.Project{
		{Repository: "github.com/upstream/repo", Path: repoDir},
	}
	entries, err := DiscoverGlobalWorktrees(baseDir, projects)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("Expected 2 entries, got %d", len(entries))
	}
	for _, entry := range entries {
		if entry.RepositoryInfo == nil {
			t.Fatalf("entry %s: missing repository info", entry.Path)
		}
		if entry.RepositoryInfo.FullPath != "github.com/upstream/repo" {
			t.Errorf("entry %s: FullPath = %q, want registered identity github.com/upstream/repo",
				entry.Path, entry.RepositoryInfo.FullPath)
		}
		if entry.RepositoryURL != "https://github.com/fork/repo.git" {
			t.Errorf("entry %s: RepositoryURL = %q, want raw origin preserved",
				entry.Path, entry.RepositoryURL)
		}
		wantSession := tmux.WorkspaceSessionName(entry.RepositoryInfo, entry.Branch, entry.Path)
		if got := entry.Model().SessionName; got != wantSession {
			t.Errorf("entry %s: SessionName = %q, want %q", entry.Path, got, wantSession)
		}
	}
}

func TestDiscoverWorktreeResolvesLinkedPathOutsideGlobalBase(t *testing.T) {
	mainDir := filepath.Join(t.TempDir(), "registered", "widget")
	repo := initRepoAt(t, mainDir, "https://github.com/fork/widget.git")
	repo.CreateBranch(t, "feature")
	worktreePath := filepath.Join(t.TempDir(), "external", "feature")
	repo.CreateWorktree(t, worktreePath, "feature")

	entry, err := DiscoverWorktree(worktreePath, []models.Project{{
		Repository: "github.com/acme/widget",
		Path:       mainDir,
	}})

	if err != nil {
		t.Fatalf("DiscoverWorktree() error = %v", err)
	}
	if utils.CanonicalPath(entry.Path) != utils.CanonicalPath(worktreePath) {
		t.Errorf("Path = %q, want %q", entry.Path, worktreePath)
	}
	if entry.RepositoryInfo == nil {
		t.Fatal("RepositoryInfo = nil")
	}
	if entry.RepositoryInfo.FullPath != "github.com/acme/widget" {
		t.Errorf(
			"RepositoryInfo.FullPath = %q, want github.com/acme/widget",
			entry.RepositoryInfo.FullPath,
		)
	}
}

func TestDiscoverGlobalWorktrees_MainAndLinkedWorktrees(t *testing.T) {
	baseDir := t.TempDir()

	repoDir := filepath.Join(baseDir, "github.com", "user", "repo", "main")
	repo := initRepoAt(t, repoDir, "https://github.com/user/repo.git")

	// Create a branch and linked worktree
	repo.CreateBranch(t, "feature")
	if err := repo.run("checkout", "main"); err != nil {
		t.Fatalf("Failed to checkout main: %v", err)
	}
	worktreeDir := filepath.Join(baseDir, "github.com", "user", "repo", "feature")
	repo.CreateWorktree(t, worktreeDir, "feature")

	entries, err := DiscoverGlobalWorktrees(baseDir, nil)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if len(entries) != 2 {
		t.Fatalf("Expected 2 entries, got %d", len(entries))
	}

	var mainCount, linkedCount int
	for _, e := range entries {
		if e.IsMain {
			mainCount++
		} else {
			linkedCount++
		}
	}
	if mainCount != 1 {
		t.Errorf("Expected 1 main worktree, got %d", mainCount)
	}
	if linkedCount != 1 {
		t.Errorf("Expected 1 linked worktree, got %d", linkedCount)
	}
}

func TestDiscoverGlobalWorktreesReportsRepositorySnapshotFailure(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo", "main")
	repo := initRepoAt(t, repoDir, "https://github.com/user/repo.git")
	repo.CreateBranch(t, "feature")
	worktreeDir := filepath.Join(baseDir, "repo", "feature")
	repo.CreateWorktree(t, worktreeDir, "feature")

	dotGit, err := os.ReadFile(filepath.Join(worktreeDir, ".git"))
	if err != nil {
		t.Fatalf("read linked worktree .git file: %v", err)
	}
	gitDir := strings.TrimSpace(
		strings.TrimPrefix(strings.TrimSpace(string(dotGit)), "gitdir: "),
	)
	if err := os.Mkdir(
		filepath.Join(gitDir, "kwt-generation"),
		0o700,
	); err != nil {
		t.Fatalf("block worktree generation initialization: %v", err)
	}

	entries, err := DiscoverGlobalWorktrees(baseDir, nil)

	if err == nil {
		t.Fatalf(
			"DiscoverGlobalWorktrees() entries = %v, want snapshot error",
			entries,
		)
	}
}

func TestDiscoverGlobalWorktreesListsEachRepositoryOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX shell wrapper")
	}

	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "github.com", "user", "repo", "main")
	repo := initRepoAt(t, repoDir, "https://github.com/user/repo.git")
	for _, branch := range []string{"feature-a", "feature-b"} {
		repo.CreateBranch(t, branch)
		repo.CreateWorktree(
			t,
			filepath.Join(baseDir, "github.com", "user", "repo", branch),
			branch,
		)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find git executable: %v", err)
	}
	countPath := filepath.Join(t.TempDir(), "worktree-list-count")
	wrapperDir := t.TempDir()
	wrapperPath := filepath.Join(wrapperDir, "git")
	wrapper := `#!/bin/sh
if [ "$1" = "worktree" ] && [ "$2" = "list" ]; then
	printf '1\n' >> "$WORKTREE_LIST_COUNT"
fi
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("WORKTREE_LIST_COUNT", countPath)
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	entries, err := DiscoverGlobalWorktrees(baseDir, nil)

	if err != nil {
		t.Fatalf("DiscoverGlobalWorktrees() error = %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("Expected 3 entries, got %d", len(entries))
	}
	count, err := os.ReadFile(countPath)
	if err != nil {
		t.Fatalf("read worktree list count: %v", err)
	}
	if got := strings.Count(string(count), "\n"); got != 1 {
		t.Fatalf("git worktree list calls = %d, want 1", got)
	}
}

func TestDiscoverGlobalWorktrees_DoesNotDescendIntoMainRepo(t *testing.T) {
	baseDir := t.TempDir()

	repoDir := filepath.Join(baseDir, "repo")
	initRepoAt(t, repoDir, "https://github.com/user/repo.git")

	// SkipDir on the main repo means nothing inside it (submodules, nested
	// repos, etc.) is ever visited. Verify only the main worktree is found.
	entries, err := DiscoverGlobalWorktrees(baseDir, nil)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if len(entries) != 1 {
		t.Fatalf("Expected 1 entry (main only), got %d", len(entries))
	}
	if !entries[0].IsMain {
		t.Error("Expected entry to be marked as main worktree")
	}
}

func TestDiscoverGlobalWorktrees_DoesNotDescendIntoLinkedWorktree(t *testing.T) {
	baseDir := t.TempDir()
	mainDir := filepath.Join(baseDir, "repo", "main")
	repo := initRepoAt(t, mainDir, "https://github.com/user/repo.git")
	repo.CreateBranch(t, "feature")
	linkedDir := filepath.Join(baseDir, "repo", "feature")
	repo.CreateWorktree(t, linkedDir, "feature")

	// Linked worktrees can contain dependency checkouts or other nested Git
	// repositories. Those implementation details are not kwt worktrees.
	nestedDir := filepath.Join(linkedDir, ".build", "checkouts", "dependency")
	initRepoAt(t, nestedDir, "https://github.com/example/dependency.git")

	entries, err := DiscoverGlobalWorktrees(baseDir, nil)

	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("Expected main and linked worktrees only, got %d entries", len(entries))
	}
	for _, entry := range entries {
		if entry.Path == nestedDir {
			t.Fatal("discovery descended into a linked worktree")
		}
	}
}

func TestExtractWorktreeCandidatesRunsConcurrentlyAndPreservesOrder(t *testing.T) {
	candidates := []worktreeCandidate{
		{path: "/worktrees/first"},
		{path: "/worktrees/second"},
	}
	started := make(chan string, len(candidates))
	release := make(chan struct{})
	type extractionResult struct {
		entries []*GlobalWorktreeEntry
		err     error
	}
	done := make(chan extractionResult, 1)

	go func() {
		entries, err := extractWorktreeCandidates(
			t.Context(),
			candidates,
			nil,
			func(
				_ context.Context,
				path string,
				_ []models.Project,
			) (*GlobalWorktreeEntry, error) {
				started <- path
				<-release
				return &GlobalWorktreeEntry{Path: path}, nil
			},
		)
		done <- extractionResult{entries: entries, err: err}
	}()

	for range candidates {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("candidate extraction ran serially")
		}
	}
	close(release)

	result := <-done
	if result.err != nil {
		t.Fatalf("Unexpected error: %v", result.err)
	}
	entries := result.entries
	if len(entries) != 2 {
		t.Fatalf("Expected 2 entries, got %d", len(entries))
	}
	if entries[0].Path != candidates[0].path || entries[1].Path != candidates[1].path {
		t.Fatalf("Candidate order changed: %#v", entries)
	}
}

func TestGetCurrentBranch_InvalidPath(t *testing.T) {
	_, err := getCurrentBranch("/nonexistent/path")
	if err == nil {
		t.Error("Expected error for invalid path")
	}
}

func TestGetCurrentCommitHash_InvalidPath(t *testing.T) {
	_, err := getCurrentCommitHash("/nonexistent/path")
	if err == nil {
		t.Error("Expected error for invalid path")
	}
}

func TestConvertToWorktreeModels_BasicConversion(t *testing.T) {
	entries := []*GlobalWorktreeEntry{
		{
			Branch:     "main",
			Path:       "/path/to/main",
			CommitHash: "abc123",
			IsMain:     true,
		},
		{
			Branch:     "feature",
			Path:       "/path/to/feature",
			CommitHash: "def456",
			IsMain:     false,
		},
	}

	worktrees := ConvertToWorktreeModels(entries, false)

	if len(worktrees) != 2 {
		t.Fatalf("Expected 2 worktrees, got %d", len(worktrees))
	}

	if worktrees[0].Branch != "main" {
		t.Errorf("Expected first branch 'main', got '%s'", worktrees[0].Branch)
	}
	if worktrees[1].Branch != "feature" {
		t.Errorf("Expected second branch 'feature', got '%s'", worktrees[1].Branch)
	}
}

func TestConvertToWorktreeModels_WithRepoName(t *testing.T) {
	repoInfo, _ := url.ParseRepositoryURL("https://github.com/testuser/testrepo.git")
	createdAt := time.Date(2026, 7, 17, 12, 30, 0, 0, time.UTC)
	entries := []*GlobalWorktreeEntry{
		{
			RepositoryInfo: repoInfo,
			Branch:         "feature",
			Path:           "/path/to/feature",
			CommitHash:     "abc123",
			IsMain:         false,
			CreatedAt:      createdAt,
		},
	}

	worktrees := ConvertToWorktreeModels(entries, true)

	if len(worktrees) != 1 {
		t.Fatalf("Expected 1 worktree, got %d", len(worktrees))
	}

	expected := "testrepo:feature"
	if worktrees[0].Branch != expected {
		t.Errorf("Expected branch '%s', got '%s'", expected, worktrees[0].Branch)
	}
	if worktrees[0].Repository != repoInfo.FullPath {
		t.Errorf("Repository = %q, want %q", worktrees[0].Repository, repoInfo.FullPath)
	}
	if !worktrees[0].CreatedAt.Equal(createdAt) {
		t.Errorf("CreatedAt = %v, want %v", worktrees[0].CreatedAt, createdAt)
	}
	wantSession := tmux.WorkspaceSessionName(repoInfo, entries[0].Branch, entries[0].Path)
	if worktrees[0].SessionName != wantSession {
		t.Errorf("SessionName = %q, want %q", worktrees[0].SessionName, wantSession)
	}
}

func TestFilterGlobalWorktrees(t *testing.T) {
	webappRepo, _ := url.ParseRepositoryURL("https://github.com/user/webapp.git")
	apiRepo, _ := url.ParseRepositoryURL("https://github.com/user/api.git")

	tests := []struct {
		name         string
		entries      []*GlobalWorktreeEntry
		pattern      string
		wantBranches []string
	}{
		{
			name: "branch match",
			entries: []*GlobalWorktreeEntry{
				{Branch: "main", Path: "/path/main"},
				{Branch: "feature-auth", Path: "/path/feature"},
				{Branch: "bugfix-login", Path: "/path/bugfix"},
			},
			pattern:      "feature",
			wantBranches: []string{"feature-auth"},
		},
		{
			name: "path match",
			entries: []*GlobalWorktreeEntry{
				{Branch: "main", Path: "/projects/webapp/main"},
				{Branch: "feature", Path: "/projects/api/feature"},
				{Branch: "test", Path: "/other/test"},
			},
			pattern:      "api",
			wantBranches: []string{"feature"},
		},
		{
			name: "repo match",
			entries: []*GlobalWorktreeEntry{
				{RepositoryInfo: webappRepo, Branch: "main", Path: "/path1"},
				{RepositoryInfo: apiRepo, Branch: "feature", Path: "/path2"},
			},
			pattern:      "webapp",
			wantBranches: []string{"main"},
		},
		{
			name: "repo colon branch match",
			entries: []*GlobalWorktreeEntry{
				{RepositoryInfo: webappRepo, Branch: "main", Path: "/path1"},
				{RepositoryInfo: webappRepo, Branch: "feature", Path: "/path2"},
			},
			pattern:      "webapp:feature",
			wantBranches: []string{"feature"},
		},
		{
			name: "case insensitive",
			entries: []*GlobalWorktreeEntry{
				{Branch: "Feature-Auth", Path: "/path"},
			},
			pattern:      "FEATURE",
			wantBranches: []string{"Feature-Auth"},
		},
		{
			name: "no matches",
			entries: []*GlobalWorktreeEntry{
				{Branch: "main", Path: "/path"},
				{Branch: "feature", Path: "/other"},
			},
			pattern: "nonexistent",
		},
		{
			name: "empty pattern matches all",
			entries: []*GlobalWorktreeEntry{
				{Branch: "main", Path: "/path"},
				{Branch: "feature", Path: "/other"},
			},
			pattern:      "",
			wantBranches: []string{"main", "feature"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matches := FilterGlobalWorktrees(tt.entries, tt.pattern)
			if len(matches) != len(tt.wantBranches) {
				t.Fatalf("FilterGlobalWorktrees(%q) returned %d matches, want %d", tt.pattern, len(matches), len(tt.wantBranches))
			}
			for i, wantBranch := range tt.wantBranches {
				if matches[i].Branch != wantBranch {
					t.Errorf("match[%d].Branch = %q, want %q", i, matches[i].Branch, wantBranch)
				}
			}
		})
	}
}

func TestIsSubmoduleGitDir(t *testing.T) {
	tests := []struct {
		name     string
		gitDir   string
		expected bool
	}{
		{
			name:     "worktree gitdir",
			gitDir:   "/path/to/repo/.git/worktrees/feature-branch",
			expected: false,
		},
		{
			name:     "relative worktree gitdir",
			gitDir:   "../../.git/worktrees/feature-branch",
			expected: false,
		},
		{
			name:     "submodule in main worktree",
			gitDir:   "/path/to/repo/.git/modules/my-submodule",
			expected: true,
		},
		{
			name:     "relative submodule in main worktree",
			gitDir:   "../../.git/modules/my-submodule",
			expected: true,
		},
		{
			name:     "submodule in linked worktree",
			gitDir:   "../../../repo/.git/worktrees/feature/modules/cm/lwip",
			expected: true,
		},
		{
			name:     "nested submodule in linked worktree",
			gitDir:   "../../../repo/.git/worktrees/feature/modules/third_party/xgrammar/xgrammar/modules/3rdparty/googletest",
			expected: true,
		},
		{
			name:     "nested submodule gitdir",
			gitDir:   "/path/to/repo/.git/modules/outer/modules/inner",
			expected: true,
		},
		{
			name:     "windows submodule gitdir",
			gitDir:   "C:\\repo\\.git\\modules\\my-submodule",
			expected: filepath.Separator == '\\', // only matches on Windows where ToSlash converts
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isSubmoduleGitDir(tt.gitDir)
			if result != tt.expected {
				t.Errorf("isSubmoduleGitDir(%q) = %v, want %v", tt.gitDir, result, tt.expected)
			}
		})
	}
}

func TestDiscoverGlobalWorktrees_SkipsSubmodules(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a directory with a submodule-style .git file
	submoduleDir := filepath.Join(tmpDir, "my-submodule")
	if err := os.MkdirAll(submoduleDir, 0755); err != nil {
		t.Fatalf("Failed to create submodule directory: %v", err)
	}

	gitContent := "gitdir: /path/to/repo/.git/modules/my-submodule"
	if err := os.WriteFile(filepath.Join(submoduleDir, ".git"), []byte(gitContent), 0644); err != nil {
		t.Fatalf("Failed to create .git file: %v", err)
	}

	entries, err := DiscoverGlobalWorktrees(tmpDir, nil)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}

	if len(entries) != 0 {
		t.Errorf("Expected no entries (submodule should be skipped), got %d", len(entries))
	}
}

func TestGlobalWorktreeEntryModelCarriesRepositoryAndCreatedAt(t *testing.T) {
	created := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	entry := &GlobalWorktreeEntry{
		RepositoryInfo: &url.RepositoryInfo{
			Host:       "github.com",
			Owner:      "wesm",
			Repository: "kwt",
			FullPath:   "github.com/wesm/kwt",
		},
		Branch:     "feature/foo",
		Path:       "/wt/github.com/wesm/kwt/feature-foo",
		CommitHash: "abc123",
		IsMain:     false,
		CreatedAt:  created,
	}

	got := entry.Model()

	if got.Repository != "github.com/wesm/kwt" {
		t.Errorf("Repository = %q, want github.com/wesm/kwt", got.Repository)
	}
	if !got.CreatedAt.Equal(created) {
		t.Errorf("CreatedAt = %v, want %v", got.CreatedAt, created)
	}
	if got.Path != entry.Path || got.Branch != entry.Branch ||
		got.CommitHash != entry.CommitHash || got.IsMain != entry.IsMain {
		t.Errorf("Model() did not copy core fields: %+v", got)
	}
	wantSession := tmux.WorkspaceSessionName(entry.RepositoryInfo, entry.Branch, entry.Path)
	if got.SessionName != wantSession || got.SessionName == "" {
		t.Errorf("SessionName = %q, want non-empty %q", got.SessionName, wantSession)
	}
}

func TestDiscoverGlobalWorktreesPopulatesCreatedAt(t *testing.T) {
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "github.com", "user", "repo", "main")
	initRepoAt(t, repoDir, "https://github.com/user/repo.git")

	entries, err := DiscoverGlobalWorktrees(baseDir, nil)
	if err != nil {
		t.Fatalf("Unexpected error: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("Expected 1 entry, got %d", len(entries))
	}
	if entries[0].CreatedAt.IsZero() {
		t.Errorf("CreatedAt should be populated from directory mtime, got zero")
	}
}

// Benchmark tests
func BenchmarkDiscoverGlobalWorktrees(b *testing.B) {
	// Create a temporary directory with multiple worktrees
	baseDir := b.TempDir()

	// Create multiple repositories and worktrees
	for i := range 10 {
		repo := &TestRepository{Path: filepath.Join(baseDir, fmt.Sprintf("repo%d", i))}
		if err := os.MkdirAll(repo.Path, 0755); err != nil {
			b.Fatalf("Failed to create repo directory: %v", err)
		}

		// Create a simple .git file for worktree simulation
		gitFile := filepath.Join(repo.Path, ".git")
		gitContent := fmt.Sprintf("gitdir: /path/to/main/repo/.git/worktrees/branch%d", i)
		if err := os.WriteFile(gitFile, []byte(gitContent), 0644); err != nil {
			b.Fatalf("Failed to create .git file: %v", err)
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// This will mostly test the filesystem walking since we don't have full git repos
		// It will return errors for the mock .git files, but tests the core discovery logic
		_, _ = DiscoverGlobalWorktrees(baseDir, nil)
	}
}

func BenchmarkFilterGlobalWorktrees(b *testing.B) {
	// Create a large slice of entries
	entries := make([]*GlobalWorktreeEntry, 1000)
	for i := range 1000 {
		entries[i] = &GlobalWorktreeEntry{
			Branch: fmt.Sprintf("branch-%d", i),
			Path:   fmt.Sprintf("/path/to/branch-%d", i),
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		FilterGlobalWorktrees(entries, "branch-500")
	}
}

func TestDiscoverGlobalWorktreesRetainsUnreadableWorktreeWithRepositoryMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode 0000 is not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	repo := NewTestRepository(t)
	g := git.New(repo.Path)
	_, err := g.RunCommand("remote", "add", "origin", "https://github.com/acme/widget.git")
	require.NoError(t, err)

	baseDir := t.TempDir()
	healthy := filepath.Join(baseDir, "healthy")
	blocked := filepath.Join(baseDir, "blocked")
	_, err = g.RunCommand("worktree", "add", "-b", "healthy", healthy)
	require.NoError(t, err)
	_, err = g.RunCommand("worktree", "add", "-b", "blocked", blocked)
	require.NoError(t, err)

	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	entries, err := DiscoverGlobalWorktreesContext(t.Context(), baseDir, []models.Project{{
		Name:       "widget",
		Path:       repo.Path,
		Repository: "github.com/acme/widget",
	}})
	require.NoError(t, err)
	require.Len(t, entries, 2)

	byPath := make(map[string]*GlobalWorktreeEntry, len(entries))
	for _, entry := range entries {
		byPath[utils.PathKey(entry.Path)] = entry
	}
	healthyEntry := byPath[utils.PathKey(healthy)]
	require.NotNil(t, healthyEntry)
	require.False(t, healthyEntry.Unreadable)
	require.Equal(t, "healthy", healthyEntry.Branch)
	require.NotNil(t, healthyEntry.RepositoryInfo)
	require.Equal(t, "github.com/acme/widget", healthyEntry.RepositoryInfo.FullPath)

	blockedEntry := byPath[utils.PathKey(blocked)]
	require.NotNil(t, blockedEntry)
	require.True(t, blockedEntry.Unreadable)
	require.NotEmpty(t, blockedEntry.UnreadableReason)
	require.Equal(t, "blocked", blockedEntry.Branch)
	require.NotNil(t, blockedEntry.RepositoryInfo)
	require.Equal(t, "github.com/acme/widget", blockedEntry.RepositoryInfo.FullPath)
}

func TestDiscoverGlobalWorktreesBoundsStalledGitFileRead(t *testing.T) {
	repo := NewTestRepository(t)
	g := git.New(repo.Path)
	_, err := g.RunCommand("remote", "add", "origin", "https://github.com/acme/widget.git")
	require.NoError(t, err)

	baseDir := t.TempDir()
	healthy := filepath.Join(baseDir, "healthy")
	stalled := filepath.Join(baseDir, "stalled")
	_, err = g.RunCommand("worktree", "add", "-b", "healthy", healthy)
	require.NoError(t, err)
	_, err = g.RunCommand("worktree", "add", "-b", "stalled", stalled)
	require.NoError(t, err)

	stalledDotGit := filepath.Join(stalled, ".git")
	oldRead := readGlobalWorktreeGit
	oldTimeout := globalGitReadTimeout
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		readGlobalWorktreeGit = oldRead
		globalGitReadTimeout = oldTimeout
	})
	globalGitReadTimeout = 50 * time.Millisecond
	readGlobalWorktreeGit = func(path string) ([]byte, error) {
		if utils.PathKey(path) == utils.PathKey(stalledDotGit) {
			<-release
			return nil, errors.New("stalled")
		}
		return os.ReadFile(path)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	entries, err := DiscoverGlobalWorktreesContext(ctx, baseDir, nil)
	require.NoError(t, err)
	require.Len(t, entries, 2)

	byPath := make(map[string]*GlobalWorktreeEntry, len(entries))
	for _, entry := range entries {
		byPath[utils.PathKey(entry.Path)] = entry
	}
	require.NotNil(t, byPath[utils.PathKey(healthy)])
	require.False(t, byPath[utils.PathKey(healthy)].Unreadable)

	stalledEntry := byPath[utils.PathKey(stalled)]
	require.NotNil(t, stalledEntry)
	require.True(t, stalledEntry.Unreadable)
	require.Contains(t, stalledEntry.UnreadableReason, "timed out")
	require.Equal(t, "stalled", stalledEntry.Branch)
	require.NotNil(t, stalledEntry.RepositoryInfo)
	require.Equal(t, "github.com/acme/widget", stalledEntry.RepositoryInfo.FullPath)
}

func TestDiscoverGlobalWorktreesSkipsNonRepoConfiguredProjectFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode 0000 is not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	repo := NewTestRepository(t)
	baseDir := t.TempDir()
	healthy := filepath.Join(baseDir, "healthy")
	blocked := filepath.Join(baseDir, "blocked")
	g := git.New(repo.Path)
	_, err := g.RunCommand("worktree", "add", "-b", "healthy", healthy)
	require.NoError(t, err)
	_, err = g.RunCommand("worktree", "add", "-b", "blocked", blocked)
	require.NoError(t, err)

	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	staleNonRepoDir := t.TempDir()
	entries, err := DiscoverGlobalWorktreesContext(t.Context(), baseDir, []models.Project{
		{Name: "stale", Path: staleNonRepoDir, Repository: "github.com/acme/stale"},
		{Name: "widget", Path: repo.Path, Repository: "github.com/acme/widget"},
	})
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestScanGlobalWorktreePathsRetainsUnreadableAndPreservesTraversalErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode 0000 is not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	repo := NewTestRepository(t)
	baseDir := t.TempDir()
	healthy := filepath.Join(baseDir, "healthy")
	blocked := filepath.Join(baseDir, "blocked")
	g := git.New(repo.Path)
	_, err := g.RunCommand("worktree", "add", "-b", "healthy", healthy)
	require.NoError(t, err)
	_, err = g.RunCommand("worktree", "add", "-b", "blocked", blocked)
	require.NoError(t, err)

	blockedDotGit := filepath.Join(blocked, ".git")
	require.NoError(t, os.Chmod(blockedDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedDotGit, 0o600) })

	scan, err := ScanGlobalWorktreePathsContext(t.Context(), baseDir)
	require.NoError(t, err)
	require.False(t, scan.Complete)
	require.Equal(t, []string{healthy}, scan.Paths)
	require.Len(t, scan.Unreadable, 1)
	require.Equal(t, blocked, scan.Unreadable[0].Path)
	require.NotEmpty(t, scan.Unreadable[0].Reason)

	oldWalk := walkGlobalWorktreePaths
	t.Cleanup(func() { walkGlobalWorktreePaths = oldWalk })
	wantErr := errors.New("walk failed")
	walkGlobalWorktreePaths = func(root string, walkFn filepath.WalkFunc) error {
		return walkFn(filepath.Join(root, "unreadable-dir"), nil, wantErr)
	}
	_, err = ScanGlobalWorktreePathsContext(t.Context(), baseDir)
	require.ErrorIs(t, err, wantErr)
}

func TestDiscoverGlobalWorktreesSurvivesUnreadableMainInBareContainer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode 0000 is not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission checks")
	}
	origin := NewTestRepository(t)
	container := t.TempDir()
	bare := filepath.Join(container, ".bare")
	mainCheckout := filepath.Join(container, "main")
	baseDir := t.TempDir()
	feature := filepath.Join(baseDir, "feature")

	_, err := git.New(origin.Path).RunCommand("clone", "--bare", origin.Path, bare)
	require.NoError(t, err)
	_, err = git.New(bare).RunCommand("remote", "set-url", "origin", "https://github.com/acme/container.git")
	require.NoError(t, err)
	_, err = git.New(bare).RunCommand("worktree", "add", mainCheckout, "main")
	require.NoError(t, err)
	_, err = git.New(bare).RunCommand("worktree", "add", "-b", "feature", feature)
	require.NoError(t, err)

	mainDotGit := filepath.Join(mainCheckout, ".git")
	require.NoError(t, os.Chmod(mainDotGit, 0o000))
	t.Cleanup(func() { _ = os.Chmod(mainDotGit, 0o600) })

	entries, err := DiscoverGlobalWorktreesContext(t.Context(), baseDir, nil)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, utils.PathKey(feature), utils.PathKey(entries[0].Path))
	require.Equal(t, "feature", entries[0].Branch)
	require.False(t, entries[0].Unreadable)
	require.NotNil(t, entries[0].RepositoryInfo)
	require.Equal(t, "github.com/acme/container", entries[0].RepositoryInfo.FullPath)
}
