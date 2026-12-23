package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

// newFilteredCheckout creates a worktree for an existing branch in a repository
// that stores secrets/ through a filter, as encryption tools do.
func newFilteredCheckout(t *testing.T, config ...string) string {
	t.Helper()
	r := NewTestRepository(t)
	for _, entry := range [][2]string{
		{"filter.crypt.clean", "sed s/^/ENC:/"},
		{"filter.crypt.smudge", "sed s/^ENC://"},
		{"filter.crypt.required", "true"},
	} {
		require.NoError(t, r.run("config", entry[0], entry[1]))
	}
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitattributes"), []byte("secrets/* filter=crypt\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(r.Path, "secrets"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "secrets", "old name"), []byte("first\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(r.Path, "secrets", "edited"), []byte("second\n"), 0o644))
	require.NoError(t, r.run("add", "-A"))
	require.NoError(t, r.run("commit", "-m", "filtered files"))
	require.Equal(t, "ENC:first", gitOutput(t, r.Path, "show", "HEAD:secrets/old name"))
	for i := 0; i+1 < len(config); i += 2 {
		require.NoError(t, r.run("config", config[i], config[i+1]))
	}
	require.NoError(t, r.run("branch", "topic"))
	path := filepath.Join(t.TempDir(), "topic")
	require.NoError(t, createForTest(t, git.New(r.Path), CreateOptions{Path: path, Branch: "topic"}))
	return path
}

func tryGit(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	command := exec.CommandContext(t.Context(), "git", args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	return string(output), err
}

func TestUnreviewedCheckoutRefusesToStoreFilteredFilesRaw(t *testing.T) {
	for _, tt := range []struct {
		name   string
		config []string
	}{
		{name: "default"},
		{name: "line ending conversion", config: []string{"core.autocrlf", "true"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := newFilteredCheckout(t, tt.config...)

			// A new time makes Git read the file through the filter again.
			later := time.Now().Add(time.Hour)
			require.NoError(t, os.Chtimes(filepath.Join(path, "secrets", "old name"), later, later))
			assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))

			require.NoError(t, os.WriteFile(filepath.Join(path, "plain.txt"), []byte("plain\n"), 0o644))
			output, err := tryGit(t, path, "add", "plain.txt")
			require.NoError(t, err, output)

			require.NoError(t, os.WriteFile(filepath.Join(path, "secrets", "new"), []byte("private\n"), 0o644))
			output, err = tryGit(t, path, "add", "-A")
			require.Error(t, err, "the file would be stored without its filter")
			assert.Contains(t, output, "kwt open")
			assert.Empty(t, gitOutput(t, path, "ls-files", "secrets/new"))

			require.NoError(t, os.WriteFile(filepath.Join(path, "secrets", "edited"), []byte("private\n"), 0o644))
			_, err = tryGit(t, path, "commit", "-m", "leak", "secrets/edited")
			require.Error(t, err)
			assert.Equal(t, "ENC:second", gitOutput(t, path, "show", "HEAD:secrets/edited"))

			output, err = tryGit(t, path, "reset", "--hard")
			require.NoError(t, err, output)
		})
	}
}

// Git runs a process command in place of clean, so kwt cannot refuse changes
// there. Reading unchanged files must still work.
func TestUnreviewedCheckoutKeepsProcessFiltersOff(t *testing.T) {
	path := newFilteredCheckout(t, "filter.crypt.process", "false", "filter.crypt.required", "false")
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(path, "secrets", "old name"), later, later))
	assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
}

func TestRestoreReviewedCheckoutTurnsFiltersBackOn(t *testing.T) {
	path := newFilteredCheckout(t)
	require.NoError(t, os.WriteFile(filepath.Join(path, "secrets", "edited"), []byte("my edit\n"), 0o644))

	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil))

	contents, err := os.ReadFile(filepath.Join(path, "secrets", "old name"))
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(contents), "unchanged files are converted")
	contents, err = os.ReadFile(filepath.Join(path, "secrets", "edited"))
	require.NoError(t, err)
	assert.Equal(t, "my edit\n", string(contents), "local changes are kept")
	assert.Equal(t, "M secrets/edited", gitOutput(t, path, "status", "--porcelain"))
	require.NoError(t, os.WriteFile(filepath.Join(path, "secrets", "new"), []byte("private\n"), 0o644))
	gitOutput(t, path, "add", "-A")
	assert.Equal(t, "ENC:private", gitOutput(t, path, "show", ":secrets/new"))
	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil), "a second open changes nothing")
}

func TestRestoreReviewedCheckoutKeepsFilesWhenTheFilterFails(t *testing.T) {
	path := newFilteredCheckout(t)
	gitOutput(t, path, "config", "--local", "filter.crypt.smudge", "false")

	err := git.RestoreReviewedCheckout(t.Context(), path, nil)

	require.ErrorContains(t, err, "crypt")
	contents, readErr := os.ReadFile(filepath.Join(path, "secrets", "old name"))
	require.NoError(t, readErr, "a failed filter must not leave the file missing")
	assert.Equal(t, "ENC:first\n", string(contents))
	assert.NotContains(t, gitOutput(t, path, "config", "--worktree", "--list"), "filter.")
	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil), "the next open continues")
}

func TestRestoreReviewedCheckoutLeavesOrdinaryWorktreesAlone(t *testing.T) {
	r := NewTestRepository(t)
	require.NoError(t, r.run("config", "extensions.worktreeConfig", "true"))
	require.NoError(t, r.run("config", "--worktree", "core.fsmonitor", "false"))
	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), r.Path, nil))
	assert.Equal(t, "false", gitOutput(t, r.Path, "config", "--worktree", "core.fsmonitor"))
}
