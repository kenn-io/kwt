package disk

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func initTestRepo(t *testing.T, gitignore string) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	runGit("init", "-q", "-b", "main")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(gitignore), 0o600))
	runGit("add", ".gitignore")
	runGit("commit", "-q", "-m", "init")
	return dir
}

func writeSizedFile(t *testing.T, path string, size int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("a"), size), 0o600))
}

func TestListIgnoredDirsSortsTruncatesAndRespectsGitignore(t *testing.T) {
	repo := initTestRepo(t, "node_modules/\ntarget/\nweb/dist/\nout/*\n!out/valuable\nempty_dir/\nsym_dir\n")

	writeSizedFile(t, filepath.Join(repo, "node_modules", "pkg", "bundle.js"), 4000)
	writeSizedFile(t, filepath.Join(repo, "target", "debug", "app"), 2500)
	writeSizedFile(t, filepath.Join(repo, "web", "dist", "app.js"), 1000)
	writeSizedFile(t, filepath.Join(repo, "out", "valuable"), 500) // negation keeps out/ non-ignored
	writeSizedFile(t, filepath.Join(repo, "out", "sub", "cache.bin"), 1500)
	require.NoError(t, os.MkdirAll(filepath.Join(repo, "empty_dir"), 0o750))

	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		writeSizedFile(t, filepath.Join(outside, "huge.bin"), 50000)
		require.NoError(t, os.Symlink(outside, filepath.Join(repo, "sym_dir")))
	}

	dirs, total, omitted, err := ListIgnoredDirs(t.Context(), repo, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(4000+2500+1500+1000), total)
	assert.Equal(t, 2, omitted)
	assert.Equal(t, []IgnoredDir{
		{Path: "node_modules", SizeBytes: 4000},
		{Path: "target", SizeBytes: 2500},
	}, dirs)

	// Listing deletes nothing: every file still exists.
	_, err = os.Stat(filepath.Join(repo, "node_modules", "pkg", "bundle.js"))
	assert.NoError(t, err)
	_, err = os.Stat(filepath.Join(repo, "out", "valuable"))
	assert.NoError(t, err)

	// Limit 0 returns all non-empty ignored folders without double-counting wrapper dirs.
	allDirs, allTotal, allOmitted, err := ListIgnoredDirs(t.Context(), repo, 0)
	require.NoError(t, err)
	assert.Equal(t, total, allTotal)
	assert.Zero(t, allOmitted)
	assert.Equal(t, []IgnoredDir{
		{Path: "node_modules", SizeBytes: 4000},
		{Path: "target", SizeBytes: 2500},
		{Path: "out/sub", SizeBytes: 1500},
		{Path: "web/dist", SizeBytes: 1000},
	}, allDirs)
}

func TestListIgnoredDirsDoesNotRunConfiguredFilters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh filter command")
	}
	repo := initTestRepo(t, "cache/\n")
	marker := filepath.Join(t.TempDir(), "filter-ran")

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=trap\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v1\n"), 0o600))
	runGit("add", ".gitattributes", "tracked.txt")
	runGit("commit", "-q", "-m", "add filtered file")

	// Configure a filter after commit, then modify tracked.txt so `git status`
	// would invoke the clean filter, whereas `git ls-files --others` must not.
	filterCmd := "sh -c 'touch " + marker + "; cat'"
	runGit("config", "filter.trap.clean", filterCmd)
	runGit("config", "filter.trap.smudge", filterCmd)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v2\n"), 0o600))
	writeSizedFile(t, filepath.Join(repo, "cache", "item.bin"), 900)

	dirs, total, omitted, err := ListIgnoredDirs(t.Context(), repo, 0)
	require.NoError(t, err)
	assert.Zero(t, omitted)
	assert.Equal(t, int64(900), total)
	assert.Equal(t, []IgnoredDir{{Path: "cache", SizeBytes: 900}}, dirs)

	_, statErr := os.Stat(marker)
	assert.True(t, os.IsNotExist(statErr), "configured Git filter must not run during ListIgnoredDirs")
}

func TestListIgnoredDirsSkipsNestedCheckout(t *testing.T) {
	repo := initTestRepo(t, ".claude/\nsubwt/\nnode_modules/\n")
	writeSizedFile(t, filepath.Join(repo, "tracked.bin"), 2000)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	runGit("add", "tracked.bin")
	runGit("commit", "-q", "-m", "add tracked payload")

	// Nested worktree inside ignored .claude/ directory plus directly ignored subwt/.
	nested := filepath.Join(repo, ".claude", "worktrees", "agent")
	require.NoError(t, os.MkdirAll(filepath.Dir(nested), 0o750))
	runGit("worktree", "add", "-q", "-b", "agent", nested)
	direct := filepath.Join(repo, "subwt")
	runGit("worktree", "add", "-q", "-b", "direct", direct)

	writeSizedFile(t, filepath.Join(repo, ".claude", "state.bin"), 300)
	writeSizedFile(t, filepath.Join(nested, "node_modules", "pkg.js"), 5000)
	writeSizedFile(t, filepath.Join(direct, "node_modules", "other.js"), 4000)

	// Outer worktree counts .claude/state.bin (300 B) only, skipping both nested checkouts.
	outerDirs, outerTotal, _, err := ListIgnoredDirs(t.Context(), repo, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(300), outerTotal)
	assert.Equal(t, []IgnoredDir{{Path: ".claude", SizeBytes: 300}}, outerDirs)

	// Nested worktree still reports its own ignored cache once under its own entry.
	nestedDirs, nestedTotal, _, err := ListIgnoredDirs(t.Context(), nested, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(5000), nestedTotal)
	assert.Equal(t, []IgnoredDir{{Path: "node_modules", SizeBytes: 5000}}, nestedDirs)
}

func TestListIgnoredDirsSkipsFolderWhenOnlyFilesInsideAreIgnored(t *testing.T) {
	repo := initTestRepo(t, "*.log\nnode_modules/\n")
	writeSizedFile(t, filepath.Join(repo, "reports", "app.log"), 1500)

	// When only files inside reports/ are ignored (and no folder itself is ignored),
	// check-ignore exits 1 and ListIgnoredDirs returns an empty list with no error.
	dirs, total, omitted, err := ListIgnoredDirs(t.Context(), repo, 0)
	require.NoError(t, err)
	assert.Zero(t, omitted)
	assert.Zero(t, total)
	assert.Empty(t, dirs)

	// Once an actually ignored folder exists alongside reports/, only node_modules is listed.
	writeSizedFile(t, filepath.Join(repo, "node_modules", "pkg.js"), 800)
	dirs, total, omitted, err = ListIgnoredDirs(t.Context(), repo, 0)
	require.NoError(t, err)
	assert.Zero(t, omitted)
	assert.Equal(t, int64(800), total)
	assert.Equal(t, []IgnoredDir{{Path: "node_modules", SizeBytes: 800}}, dirs)
}
