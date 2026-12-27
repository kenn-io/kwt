package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

// newFilteredCheckout creates a worktree for an existing branch in a repository
// that stores secrets/ through a filter, as encryption tools do.
func newFilteredCheckout(t *testing.T, attributes string, config ...string) string {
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
	if attributes != "" {
		require.NoError(t, os.WriteFile(filepath.Join(r.Path, ".gitattributes"), []byte("secrets/* filter=crypt"+attributes+"\n"), 0o644))
		require.NoError(t, r.run("add", ".gitattributes"))
		require.NoError(t, r.run("commit", "-m", "attributes"))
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
		name       string
		attributes string
		config     []string
	}{
		{name: "default"},
		{name: "line ending conversion", config: []string{"core.autocrlf", "true"}},
		{name: "encoding conversion", attributes: " working-tree-encoding=UTF-16LE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := newFilteredCheckout(t, tt.attributes, tt.config...)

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
	path := newFilteredCheckout(t, "", "filter.crypt.process", "false", "filter.crypt.required", "false")
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(path, "secrets", "old name"), later, later))
	assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
}

// These filters store files as they are, or are ones where Git ignores clean, so
// there is nothing to protect.
func TestUnreviewedCheckoutAcceptsChangesWithoutAStoringFilter(t *testing.T) {
	for name, config := range map[string][]string{
		"checkout only": {"filter.crypt.clean", "", "filter.crypt.required", "false"},
		"empty process": {"filter.crypt.process", "", "filter.crypt.required", "false"},
	} {
		t.Run(name, func(t *testing.T) {
			path := newFilteredCheckout(t, "", config...)
			later := time.Now().Add(time.Hour)
			require.NoError(t, os.Chtimes(filepath.Join(path, "secrets", "old name"), later, later))
			assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
			require.NoError(t, os.WriteFile(filepath.Join(path, "secrets", "new"), []byte("new\n"), 0o644))
			gitOutput(t, path, "add", "-A")
			assert.Equal(t, "new", gitOutput(t, path, "show", ":secrets/new"))
		})
	}
}

func TestRestoreReviewedCheckoutTurnsFiltersBackOn(t *testing.T) {
	path := newFilteredCheckout(t, "")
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

// Without required, Git writes the stored contents of a file whose filter fails
// and reports success.
func TestRestoreReviewedCheckoutNamesTheFilesThatAFailedFilterLeavesMissing(t *testing.T) {
	for _, required := range []string{"true", "false"} {
		t.Run("required="+required, func(t *testing.T) {
			path := newFilteredCheckout(t, "", "filter.crypt.required", required, "filter.crypt.smudge", "false")

			err := git.RestoreReviewedCheckout(t.Context(), path, nil)

			require.ErrorContains(t, err, "did not convert 2 of the files")
			require.ErrorContains(t, err, "git -c filter.<name>.required=true checkout --ignore-skip-worktree-bits -- <file>: secrets/edited, secrets/old name:")
			assert.NotContains(t, gitOutput(t, path, "config", "--worktree", "--list"), "filter.")
			require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil), "the next open continues")

			gitOutput(t, path, "config", "--local", "filter.crypt.smudge", "sed s/^ENC://")
			gitOutput(t, path, "-c", "filter.crypt.required=true", "checkout", "--ignore-skip-worktree-bits", "--", "secrets/edited", "secrets/old name")
			contents, readErr := os.ReadFile(filepath.Join(path, "secrets", "old name"))
			require.NoError(t, readErr)
			assert.Equal(t, "first\n", string(contents), "the advice restores the files")
			assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
		})
	}
}

func TestRestoreReviewedCheckoutKeepsWhatItConvertedBeforeAFilterFails(t *testing.T) {
	path := newFilteredCheckout(t, "")
	gitOutput(t, path, "config", "--local", "filter.crypt.smudge", "if [ %f = secrets/edited ]; then sed s/^ENC://; else false; fi")

	err := git.RestoreReviewedCheckout(t.Context(), path, nil)

	require.ErrorContains(t, err, "<file>: secrets/old name:")
	assert.Equal(t, "D \"secrets/old name\"", gitOutput(t, path, "status", "--porcelain"), "the converted file is unchanged for Git")
}

func TestRestoreReviewedCheckoutLeavesAFileWhosePermissionsChanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such permissions")
	}
	for name, mode := range map[string]os.FileMode{"private": 0o600, "executable": 0o755} {
		t.Run(name, func(t *testing.T) {
			path := newFilteredCheckout(t, "")
			// The result must not depend on the umask of the test run.
			require.NoError(t, os.Chmod(filepath.Join(path, ".git"), 0o644)) //nolint:gosec // Git writes it with these permissions.
			file := filepath.Join(path, "secrets", "old name")
			require.NoError(t, os.Chmod(file, mode))

			err := git.RestoreReviewedCheckout(t.Context(), path, nil)

			require.ErrorContains(t, err, "<file>: secrets/old name: the permissions of secrets/old name were changed")
			info, statErr := os.Stat(file)
			require.NoError(t, statErr)
			assert.Equal(t, mode, info.Mode().Perm())
			contents, readErr := os.ReadFile(file)
			require.NoError(t, readErr)
			assert.Equal(t, "ENC:first\n", string(contents), "others may not read it decrypted")
			contents, readErr = os.ReadFile(filepath.Join(path, "secrets", "edited"))
			require.NoError(t, readErr)
			assert.Equal(t, "second\n", string(contents), "other files are converted")
		})
	}
}

// Some file systems cannot store the executable bit, and Git ignores it there.
func TestRestoreReviewedCheckoutIgnoresTheExecutableBitWhenGitDoes(t *testing.T) {
	path := newFilteredCheckout(t, "", "core.fileMode", "false")
	file := filepath.Join(path, "secrets", "old name")
	info, err := os.Stat(file)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(file, info.Mode().Perm()|0o100))
	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil))
	contents, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(contents))
}

func TestRestoreReviewedCheckoutConvertsAFileThatGitIsToldToSkip(t *testing.T) {
	path := newFilteredCheckout(t, "")
	gitOutput(t, path, "update-index", "--skip-worktree", "secrets/old name")

	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil))

	contents, err := os.ReadFile(filepath.Join(path, "secrets", "old name"))
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(contents))
	assert.Equal(t, "S secrets/old name", gitOutput(t, path, "ls-files", "-v", "secrets/old name"), "the mark stays")
	assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
}

// A filter can take minutes, for example while it downloads. The smudge command
// here saves one file while it converts another. It also stages everything, as
// another program could do then.
func TestRestoreReviewedCheckoutKeepsAnEditSavedDuringConversion(t *testing.T) {
	path := newFilteredCheckout(t, "")
	edited := filepath.Join(path, "secrets", "old name")
	gitOutput(t, path, "config", "--local", "filter.crypt.smudge",
		"if [ %f = secrets/edited ]; then printf 'my edit' > '"+filepath.ToSlash(edited)+"'; git add -A; fi; sed s/^ENC://")

	err := git.RestoreReviewedCheckout(t.Context(), path, nil)

	require.ErrorContains(t, err, "secrets/old name")
	assert.NotContains(t, err.Error(), "delete", "deleting the file would lose the edit")
	contents, readErr := os.ReadFile(edited)
	require.NoError(t, readErr)
	assert.Equal(t, "my edit", string(contents))
	assert.Equal(t, "ENC:my edit", gitOutput(t, path, "show", ":secrets/old name"))
	assert.Equal(t, ".gitattributes\nsecrets/old name", gitOutput(t, path, "ls-files", ".gitattributes", "secrets"), "no other contents were there to stage")
}

func TestRestoreReviewedCheckoutAcceptsAFilterWithoutACheckoutCommand(t *testing.T) {
	path := newFilteredCheckout(t, "", "filter.crypt.required", "false", "filter.crypt.smudge", "",
		"filter.crypt.clean", "sed '/^ENC:/!s/^/ENC:/'")
	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil))
	assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
}

// kwt holds its repository lock here, and a hook that runs kwt would wait for it.
func TestRestoreReviewedCheckoutRunsNoHooks(t *testing.T) {
	path := newFilteredCheckout(t, "")
	hooks, marker := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-index-change"), []byte("#!/bin/sh\n: > '"+filepath.ToSlash(marker)+"'\n"), 0o755)) //nolint:gosec // Git runs only executable hooks.
	gitOutput(t, path, "config", "--local", "core.hooksPath", hooks)

	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), path, nil))

	assert.NoFileExists(t, marker)
	assert.Equal(t, hooks, gitOutput(t, path, "config", "core.hooksPath"), "later commands run them")
}

func TestRestoreReviewedCheckoutLeavesOrdinaryWorktreesAlone(t *testing.T) {
	r := NewTestRepository(t)
	require.NoError(t, r.run("config", "extensions.worktreeConfig", "true"))
	require.NoError(t, r.run("config", "--worktree", "core.fsmonitor", "false"))
	require.NoError(t, git.RestoreReviewedCheckout(t.Context(), r.Path, nil))
	assert.Equal(t, "false", gitOutput(t, r.Path, "config", "--worktree", "core.fsmonitor"))
}
