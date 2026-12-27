package worktree

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

// newFilteredRepository stores secrets/ through a filter, as encryption tools do.
func newFilteredRepository(t *testing.T, attributes string, config ...string) *TestRepository {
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
	return r
}

func addTopic(t *testing.T, r *TestRepository) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "topic")
	require.NoError(t, createForTest(t, git.New(r.Path), CreateOptions{Path: path, Branch: "topic"}))
	return path
}

func newFilteredCheckout(t *testing.T, attributes string, config ...string) string {
	t.Helper()
	return addTopic(t, newFilteredRepository(t, attributes, config...))
}

// assertRefusesPlainText saves a private file and checks that Git does not store it.
func assertRefusesPlainText(t *testing.T, path string) {
	t.Helper()
	private := filepath.Join(path, "secrets", "private")
	require.NoError(t, os.WriteFile(private, []byte("private\n"), 0o644))
	output, err := tryGit(t, path, "add", "-A")
	require.Error(t, err, "the file would be stored without its filter")
	assert.Contains(t, output, "the crypt filter is off")
	require.NoError(t, os.Remove(private))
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

// Git passes these variables to an alias that runs kwt.
func TestUnreviewedCheckoutRefusesPlainTextWithInheritedBindings(t *testing.T) {
	r := newFilteredRepository(t, "")
	t.Setenv("GIT_DIR", filepath.Join(r.Path, ".git"))
	t.Setenv("GIT_WORK_TREE", r.Path)
	path := addTopic(t, r)
	require.NoError(t, os.Unsetenv("GIT_DIR"))
	require.NoError(t, os.Unsetenv("GIT_WORK_TREE"))
	assertRefusesPlainText(t, path)
}

// Git copies the primary checkout's own configuration to a new worktree, and Kit
// replaces the filter commands in the copy.
func TestUnreviewedCheckoutRefusesPlainTextWithoutTheFilterCommands(t *testing.T) {
	for name, shared := range map[string]bool{"whole filter": false, "clean command": true} {
		t.Run(name, func(t *testing.T) {
			r := newFilteredRepository(t, "")
			require.NoError(t, r.run("config", "--remove-section", "filter.crypt"))
			if shared {
				require.NoError(t, r.run("config", "filter.crypt.smudge", "sed s/^ENC://"))
				require.NoError(t, r.run("config", "filter.crypt.required", "2"), "Git takes a number as true")
			}
			require.NoError(t, r.run("config", "extensions.worktreeConfig", "true"))
			require.NoError(t, r.run("config", "--worktree", "filter.crypt.clean", "sed s/^/ENC:/"))
			path := addTopic(t, r)
			assertRefusesPlainText(t, path)

			advice, err := git.RestoreReviewedCheckout(t.Context(), path, nil)

			require.NoError(t, err)
			require.Len(t, advice, 1)
			assertRefusesPlainText(t, path)
		})
	}
}

// An older kwt let Git stage plain text. Nothing in the checkout shows it then.
func TestRestoreReviewedCheckoutWarnsAboutAStagedFileThatIsMissing(t *testing.T) {
	r := newFilteredRepository(t, "")
	require.NoError(t, r.run("checkout", "topic"))
	require.NoError(t, r.run("rm", "-r", "secrets"))
	require.NoError(t, r.run("commit", "-m", "no files"))
	require.NoError(t, r.run("checkout", "main"))
	path := addTopic(t, r)
	private := filepath.Join(path, "secrets", "private")
	require.NoError(t, os.Mkdir(filepath.Dir(private), 0o755))
	require.NoError(t, os.WriteFile(private, []byte("private\n"), 0o644))
	gitOutput(t, path, "-c", "filter.crypt.clean=", "-c", "filter.crypt.required=false", "add", "-A")
	require.NoError(t, os.Remove(private))

	advice, err := git.RestoreReviewedCheckout(t.Context(), path, nil)

	require.NoError(t, err)
	require.Len(t, advice, 1)
	assert.Contains(t, advice[0], "git reset --no-refresh")
}

// adviceSteps returns the command in the advice as arguments for Git. Git runs an
// alias in the shell that its filters use, also on Windows.
func adviceSteps(t *testing.T, advice []string) []string {
	t.Helper()
	require.Len(t, advice, 1)
	_, steps, found := strings.Cut(advice[0], "such as bash: ")
	require.True(t, found, advice[0])
	return []string{"-c", "alias.steps=!" + steps, "steps"}
}

func TestReviewedCheckoutStaysProtectedWhenTheAdviceFails(t *testing.T) {
	path := newFilteredCheckout(t, "")
	advice, err := git.RestoreReviewedCheckout(t.Context(), path, nil)
	require.NoError(t, err)
	steps := adviceSteps(t, advice)
	gitOutput(t, path, "config", "--local", "filter.crypt.smudge", "false")

	_, err = tryGit(t, path, steps...)

	require.Error(t, err)
	assertRefusesPlainText(t, path)
	contents, err := os.ReadFile(filepath.Join(path, "secrets", "old name"))
	require.NoError(t, err, "Git stops at the first file")
	assert.Equal(t, "ENC:first\n", string(contents))

	gitOutput(t, path, "config", "--local", "filter.crypt.smudge", "sed s/^ENC://")
	gitOutput(t, path, "-c", "filter.crypt.smudge=cat", "checkout", "--", "secrets/edited")
	assert.Empty(t, gitOutput(t, path, "status", "--porcelain"), "the guide restores the missing file this way")
	// Both runs can fall in the same second here, so this one takes another year.
	steps[1] = strings.Replace(steps[1], "+2000", "+2001", 1)
	gitOutput(t, path, steps...)
	assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
	contents, err = os.ReadFile(filepath.Join(path, "secrets", "old name"))
	require.NoError(t, err)
	assert.Equal(t, "first\n", string(contents))
}

// Kit turns the hooks folder on before the hooks that the configuration defines.
func TestRestoreReviewedCheckoutContinuesAnInterruptedOpen(t *testing.T) {
	r := NewTestRepository(t)
	require.NoError(t, r.run("config", "hook.check.command", "true"))
	require.NoError(t, r.run("config", "hook.check.event", "pre-commit"))
	require.NoError(t, r.run("branch", "topic"))
	path := addTopic(t, r)
	// The state after an interruption: the hooks path is gone, the rest is not.
	gitOutput(t, path, "config", "--worktree", "kwt.opening", "true")
	gitOutput(t, path, "config", "--worktree", "--unset", "core.hooksPath")
	require.Equal(t, "false", gitOutput(t, path, "config", "--worktree", "hook.check.enabled"))

	unreviewed, err := git.IsUnreviewedCheckout(t.Context(), path)
	require.NoError(t, err)
	assert.True(t, unreviewed)
	_, err = git.RestoreReviewedCheckout(t.Context(), path, nil)

	require.NoError(t, err)
	assert.Empty(t, gitOutput(t, path, "config", "--worktree", "--list"))
}

func TestRestoreReviewedCheckoutKeepsRefusingUntilTheFilesAreConverted(t *testing.T) {
	for name, older := range map[string]bool{"this version": false, "older version or interrupted": true} {
		t.Run(name, func(t *testing.T) {
			path := newFilteredCheckout(t, "")
			if older {
				for variable, value := range map[string]string{"clean": "", "process": "", "smudge": "", "required": "false"} {
					gitOutput(t, path, "config", "--worktree", "filter.crypt."+variable, value)
				}
			}

			advice, err := git.RestoreReviewedCheckout(t.Context(), path, nil)

			require.NoError(t, err)
			require.Len(t, advice, 1)
			unreviewed, err := git.IsUnreviewedCheckout(t.Context(), path)
			require.NoError(t, err)
			assert.False(t, unreviewed, "hooks are on")
			assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
			contents, err := os.ReadFile(filepath.Join(path, "secrets", "old name"))
			require.NoError(t, err)
			assert.Equal(t, "ENC:first\n", string(contents), "opening changes no files")
			assertRefusesPlainText(t, path)

			again, err := git.RestoreReviewedCheckout(t.Context(), path, nil)
			require.NoError(t, err)
			assert.Equal(t, advice, again, "each open repeats it")
			gitOutput(t, path, adviceSteps(t, advice)...)
			again, err = git.RestoreReviewedCheckout(t.Context(), path, nil)
			require.NoError(t, err)
			assert.Empty(t, again)
			for name, want := range map[string]string{"old name": "first\n", "edited": "second\n"} {
				contents, err := os.ReadFile(filepath.Join(path, "secrets", name))
				require.NoError(t, err)
				assert.Equal(t, want, string(contents))
			}
			assert.Empty(t, gitOutput(t, path, "status", "--porcelain"))
			require.NoError(t, os.WriteFile(filepath.Join(path, "secrets", "new"), []byte("private\n"), 0o644))
			gitOutput(t, path, "add", "-A")
			assert.Equal(t, "ENC:private", gitOutput(t, path, "show", ":secrets/new"))
		})
	}
}

func TestRestoreReviewedCheckoutTurnsFiltersOnThatCannotConvertTwice(t *testing.T) {
	for name, tt := range map[string]struct {
		config []string
		unused bool
		advice int
	}{
		"no file uses it":     {unused: true},
		"no checkout command": {config: []string{"filter.crypt.required", "false", "filter.crypt.smudge", ""}},
		// kwt cannot refuse changes for it, so off would mean plain text.
		"process command": {config: []string{"filter.crypt.process", "false", "filter.crypt.required", "false"}, advice: 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newFilteredRepository(t, "", tt.config...)
			if tt.unused {
				require.NoError(t, r.run("checkout", "topic"))
				require.NoError(t, r.run("rm", "-r", "secrets"))
				require.NoError(t, r.run("commit", "-m", "no files"))
				require.NoError(t, r.run("checkout", "main"))
			}
			path := addTopic(t, r)

			advice, err := git.RestoreReviewedCheckout(t.Context(), path, nil)

			require.NoError(t, err)
			assert.Len(t, advice, tt.advice)
			assert.NotContains(t, gitOutput(t, path, "config", "--worktree", "--list"), "filter.")
		})
	}
}

func TestRestoreReviewedCheckoutLeavesOrdinaryWorktreesAlone(t *testing.T) {
	r := NewTestRepository(t)
	require.NoError(t, r.run("config", "extensions.worktreeConfig", "true"))
	require.NoError(t, r.run("config", "--worktree", "core.fsmonitor", "false"))
	// Git keeps no configuration file for this one.
	linked := filepath.Join(t.TempDir(), "linked")
	require.NoError(t, r.run("-c", "extensions.worktreeConfig=false", "worktree", "add", "-b", "linked", linked))
	require.NoError(t, os.RemoveAll(gitOutput(t, linked, "rev-parse", "--path-format=absolute", "--git-path", "config.worktree")))
	for _, path := range []string{r.Path, linked} {
		advice, err := git.RestoreReviewedCheckout(t.Context(), path, nil)
		require.NoError(t, err)
		assert.Empty(t, advice)
	}
	assert.Equal(t, "false", gitOutput(t, r.Path, "config", "--worktree", "core.fsmonitor"))
}
