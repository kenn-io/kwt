package cmdtest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/utils"
	shared "go.kenn.io/kwt/worktree"
)

func CanonicalPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return resolved
}

// NewLinkedCheckout creates a linked checkout with the generation
// kwt's inventory assigns to every worktree it lists.
func NewLinkedCheckout(t *testing.T) (string, string) {
	t.Helper()
	repo := NewRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	Git(t, repo, "worktree", "add", "-b", "directory-guard", checkout)
	EnsureGeneration(t, repo, checkout)
	return repo, checkout
}

func EnsureGeneration(t *testing.T, repo, checkout string) string {
	t.Helper()
	generation, err := OpenWorktrees(t, git.New(repo)).EnsureIdentity(t.Context(), checkout, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	return generation
}

func OpenWorktrees(t *testing.T, g *git.Git) *shared.Repository {
	t.Helper()
	repo, err := g.WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)
	return repo
}

func copyRepoTemplate(t *testing.T, repoPath string) {
	t.Helper()
	templateDir := ensureRepoTemplate(t)
	require.NoError(t, os.CopyFS(repoPath, os.DirFS(templateDir)))
}

func ensureRepoTemplate(t *testing.T) string {
	t.Helper()
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if repoTemplate != "" {
		return repoTemplate
	}
	dir := cacheDir(t, "repo-template")
	Git(t, "", "init", "-b", "main", dir)
	// Keep background maintenance from changing files while tests copy this repository.
	Git(t, dir, "config", "maintenance.auto", "false")
	Git(t, dir, "config", "user.name", "Test User")
	Git(t, dir, "config", "user.email", "test@example.com")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test Repository\n"), 0o644))
	Git(t, dir, "add", ".")
	Git(t, dir, "commit", "-m", "Initial commit")
	repoTemplate = dir
	return dir
}

func NewRepo(t *testing.T) string {
	t.Helper()

	return NewRepoAt(t, filepath.Join(t.TempDir(), "repo"))
}

func NewShortRoot(t *testing.T) string {
	t.Helper()

	root, err := os.MkdirTemp("", "kwt-tui-")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, os.RemoveAll(root))
	})
	return root
}

func NewRepoAt(t *testing.T, repoPath string) string {
	t.Helper()

	copyRepoTemplate(t, repoPath)
	return repoPath
}

func Git(t *testing.T, dir string, args ...string) {
	t.Helper()
	_ = GitOutput(t, dir, args...)
}

func GitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, fmt.Sprintf("git %s failed:\n%s", strings.Join(args, " "), output))
	return string(output)
}

// PersistedGeneration reads the generation marker without creating one,
// so it fails when creation did not persist the marker.
func PersistedGeneration(t *testing.T, repoPath, worktreePath string) string {
	t.Helper()
	generation, err := OpenWorktrees(t, git.New(repoPath)).ReadIdentity(t.Context(), worktreePath, "kwt-generation")
	require.NoError(t, err)
	return generation
}

func WorktreeGeneration(
	t *testing.T,
	repoPath string,
	worktreePath string,
) string {
	t.Helper()
	worktrees, err := OpenWorktrees(t, git.New(repoPath)).List(t.Context(), shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	for _, worktree := range worktrees {
		if utils.CanonicalPath(worktree.Path) ==
			utils.CanonicalPath(worktreePath) {
			require.NotEmpty(t, worktree.Generation)
			return worktree.Generation
		}
	}
	t.Fatalf("worktree %s not found", worktreePath)
	return ""
}

func ChangeDir(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(orig) })
}

func GitWithoutConfig(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v in %s: %s", args, dir, string(out))
}

func BranchExists(t *testing.T, repoPath string, branch string) bool {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = repoPath
	return cmd.Run() == nil
}
