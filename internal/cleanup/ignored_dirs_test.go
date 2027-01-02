package cleanup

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

	// Set status.showUntrackedFiles=no to confirm -unormal overrides it.
	cmd := exec.CommandContext(t.Context(), "git", "config", "status.showUntrackedFiles", "no")
	cmd.Dir = repo
	require.NoError(t, cmd.Run())

	writeSizedFile(t, filepath.Join(repo, "node_modules", "pkg", "bundle.js"), 4000)
	writeSizedFile(t, filepath.Join(repo, "target", "debug", "app"), 2500)
	writeSizedFile(t, filepath.Join(repo, "web", "dist", "app.js"), 1000)
	writeSizedFile(t, filepath.Join(repo, "web", "notes.txt"), 9999) // untracked, not ignored
	writeSizedFile(t, filepath.Join(repo, "out", "valuable"), 500)   // negation keeps out/ non-ignored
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

	// Limit 0 returns all non-empty ignored folders in size order.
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

func TestListIgnoredDirsIgnoresRenameSourceWithBangPrefix(t *testing.T) {
	repo := initTestRepo(t, "cache/\n")
	writeSizedFile(t, filepath.Join(repo, "!! fake", "file.txt"), 500)
	writeSizedFile(t, filepath.Join(repo, "cache", "data.bin"), 800)

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, string(out))
	}
	runGit("add", "!! fake/file.txt")
	runGit("commit", "-q", "-m", "add bang dir")
	runGit("mv", "!! fake/file.txt", "renamed.txt")

	dirs, total, omitted, err := ListIgnoredDirs(t.Context(), repo, 0)
	require.NoError(t, err)
	assert.Zero(t, omitted)
	assert.Equal(t, int64(800), total)
	assert.Equal(t, []IgnoredDir{{Path: "cache", SizeBytes: 800}}, dirs)
}
