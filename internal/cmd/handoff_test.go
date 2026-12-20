package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	dashboard "go.kenn.io/kwt/internal/tui"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

func handoffFixture(t *testing.T) (string, string) {
	t.Helper()
	root := newShortTUITestRoot(t)
	initCommandTestConfig(t, filepath.Join(root, "trees"))
	source := newTUITestRepoAt(t, filepath.Join(root, "source"))
	runTUITestGit(t, source, "remote", "add", "origin", "https://github.com/example/handoff.git")
	t.Chdir(source)
	return source, filepath.Join(root, "transfer.kwt")
}

func cloneHandoffReceiver(t *testing.T, source string) string {
	t.Helper()
	receiver := filepath.Join(filepath.Dir(source), "receiver")
	runTUITestGit(t, source, "clone", source, receiver)
	origin := strings.TrimSpace(runTUITestGitOutput(t, source, "remote", "get-url", "origin"))
	runTUITestGit(t, receiver, "remote", "set-url", "origin", origin)
	return receiver
}

func TestHandoffExportRequiresOnlyGlobalConfig(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	require.NoError(t, os.WriteFile(filepath.Join(source, ".kwt.toml"), []byte("invalid = ["), 0600))
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err, out)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("KWT_HOME"), "config.toml"), []byte("invalid = ["), 0600))
	_, err = handoffCLI(t, "export", file+".other")
	require.Error(t, err)
	require.NoFileExists(t, file+".other")
}

func TestHandoffLinkedSourcePublishesOnlyAfterImport(t *testing.T) {
	resetFleetCommandDeps(t)
	source, file := handoffFixture(t)
	linked := filepath.Join(filepath.Dir(source), "linked")
	runTUITestGit(t, source, "worktree", "add", "-b", "linked", linked)
	t.Chdir(linked)
	runTUITestGit(t, linked, "rm", "README.md")
	require.NoError(t, os.WriteFile(filepath.Join(linked, "private-name"), []byte("secret"), 0600))
	var calls int
	publishFleetBestEffortForCommand = func(cmd *cobra.Command, cfg *models.Config) {
		calls++
		require.True(t, cfg.Fleet.Enabled)
		require.True(t, tuiTestBranchExists(t, source, "carry-linked"))
		_, _ = cmd.ErrOrStderr().Write([]byte("warning: simulated publish failure\n"))
	}
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err, out)
	require.Zero(t, calls)
	out, err = handoffCLI(t, "import", "--dry-run", file)
	require.NoError(t, err, out)
	require.Zero(t, calls)
	_, err = handoffCLI(t, "import", file, "bad branch")
	require.Error(t, err)
	require.Zero(t, calls)
	out, err = handoffCLI(t, "import", file, "carry-linked")
	require.NoError(t, err, out)
	require.Equal(t, 1, calls)
	require.Contains(t, out, "warning: simulated publish failure")
}

func TestHandoffPreservesInterference(t *testing.T) {
	for _, change := range []string{"conflict", "unrelated", "branch", "staged", "ignored", "hidden", "project"} {
		t.Run(change, func(t *testing.T) {
			source, file := handoffFixture(t)
			runTUITestGit(t, source, "rm", "README.md")
			_, err := handoffCLI(t, "export", file)
			require.NoError(t, err)
			bundle, err := worktree.ReadHandoff(t.Context(), source, file, &models.Config{})
			require.NoError(t, err)
			cfg, err := config.Load()
			require.NoError(t, err)
			created, err := worktree.New(git.NewWithContext(t.Context(), source), cfg).Create(t.Context(), bundle.CreateOptions("carry"))
			require.NoError(t, err)
			readme := filepath.Join(created.Path, "README.md")
			watcher := filepath.Join(created.Path, "watcher")
			switch change {
			case "project":
				runTUITestGit(t, source, "remote", "set-url", "origin", "https://github.com/example/other.git")
			case "branch":
				runTUITestGit(t, created.Path, "checkout", "-b", "other")
			case "hidden":
				runTUITestGit(t, created.Path, "update-index", "--assume-unchanged", "README.md")
				watcher = readme
			case "conflict":
				watcher = readme
			case "ignored":
				require.NoError(t, os.WriteFile(filepath.Join(source, ".git", "info", "exclude"), []byte("watcher\n"), 0600))
			}
			if change != "branch" && change != "project" {
				require.NoError(t, os.WriteFile(watcher, []byte("independent edit"), 0600))
				if change == "staged" {
					runTUITestGit(t, created.Path, "add", "watcher")
				}
			}
			err = installHandoff(t.Context(), source, created, bundle, cfg)
			require.ErrorContains(t, err, created.Path)
			require.FileExists(t, readme)
			if change == "branch" {
				require.Equal(t, "other", strings.TrimSpace(runTUITestGitOutput(t, created.Path, "branch", "--show-current")))
			} else if change != "project" {
				data, err := os.ReadFile(watcher)
				require.NoError(t, err)
				require.Equal(t, "independent edit", string(data))
			}
			require.True(t, tuiTestBranchExists(t, source, "carry"))
			reg, err := registry.New()
			require.NoError(t, err)
			entry, ok := reg.Get(created.Path)
			require.True(t, ok)
			require.Equal(t, created.IdentityValue, entry.Generation)
		})
	}
}

func handoffCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	oldInitErr := configInitErr
	t.Cleanup(func() { configInitErr = oldInitErr })
	cmd := newHandoffCommand()
	cmd.SetContext(t.Context())
	cmd.SetArgs(args)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.Execute()
	return out.String(), err
}

func TestHandoffTransfer(t *testing.T) {
	source, file := handoffFixture(t)
	write := func(name, stringData string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(stringData), 0600))
	}
	write("binary", "old\x00")
	write("delete me", "old")
	write("middle", "start\nmiddle\nend\n")
	runTUITestGit(t, source, "add", ".")
	runTUITestGit(t, source, "commit", "-m", "fixture")
	base := strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	write("binary", "first")
	write("added", "staged secret")
	runTUITestGit(t, source, "add", "binary", "added")
	write("binary", "new\x00value")
	write("added", "final secret")
	write("omitted", "private")
	insert := "start\ninserted\nmiddle\nend\n"
	write("middle", insert)
	t.Setenv("GIT_DIFF_OPTS", "--unified=0")
	require.NoError(t, os.Remove(filepath.Join(source, "delete me")))
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err, out)
	require.Contains(t, out, "omitted")
	require.Contains(t, out, "unstaged")
	require.NotContains(t, out, "secret")
	_, err = handoffCLI(t, "export", file)
	require.Error(t, err)
	// The destination is dirty and has moved past the base.
	runTUITestGit(t, source, "commit", "-m", "later")
	write("dirty", "staged here")
	runTUITestGit(t, source, "add", "dirty")
	snapshot := func() string {
		t.Helper()
		index, err := os.ReadFile(filepath.Join(source, ".git", "index"))
		require.NoError(t, err)
		sum := sha256.Sum256(index)
		return string(sum[:]) + runTUITestGitOutput(t, source, "show-ref") + runTUITestGitOutput(t, source, "worktree", "list", "--porcelain")
	}
	before := snapshot()
	out, err = handoffCLI(t, "import", "--dry-run", file)
	require.NoError(t, err, out)
	require.Contains(t, out, base)
	require.NotContains(t, out, "secret")
	require.Equal(t, before, snapshot())
	checked, err := worktree.ReadHandoff(t.Context(), source, file, &models.Config{})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("replacement"), 0600))
	cfg, err := config.Load()
	require.NoError(t, err)
	path, err := materializeHandoff(t.Context(), source, "carry", checked, cfg)
	require.NoError(t, err)
	require.Equal(t, base, strings.TrimSpace(runTUITestGitOutput(t, path, "rev-parse", "HEAD")))
	require.Empty(t, runTUITestGitOutput(t, path, "diff", "--cached", "--name-only"))
	for name, want := range map[string]string{"binary": "new\x00value", "added": "final secret", "middle": insert} {
		data, err := os.ReadFile(filepath.Join(path, name))
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	require.NoFileExists(t, filepath.Join(path, "omitted"))
	require.NoFileExists(t, filepath.Join(path, "delete me"))
	reg, err := registry.New()
	require.NoError(t, err)
	entry, ok := reg.Get(path)
	require.True(t, ok)
	require.True(t, entry.UnreviewedRemoteSource)
	require.Equal(t, "dirty", strings.TrimSpace(runTUITestGitOutput(t, source, "diff", "--cached", "--name-only")))
}

func TestHandoffRejectsInvalid(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err, out)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	runTUITestGit(t, source, "remote", "set-url", "origin", "git@github.com:example/other.git")
	_, err = handoffCLI(t, "import", "--dry-run", file)
	require.ErrorContains(t, err, "project")
	runTUITestGit(t, source, "remote", "set-url", "origin", "git@github.com:example/handoff.git")
	corrupt := bytes.Clone(data)
	corrupt[len(corrupt)-1] ^= 1
	for _, bad := range [][]byte{corrupt, data[:len(data)-1], append(data, 1), bytes.Repeat([]byte("X"), 8192)} {
		require.NoError(t, os.WriteFile(file, bad, 0600))
		_, err = handoffCLI(t, "import", file, "invalid")
		require.Error(t, err)
		require.False(t, tuiTestBranchExists(t, source, "invalid"))
	}
}

func TestHandoffInterrupted(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err, out)
	bundle, err := worktree.ReadHandoff(t.Context(), source, file, &models.Config{})
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	m := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	created, err := m.Create(t.Context(), bundle.CreateOptions("cancelled"))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = installHandoff(ctx, source, created, bundle, cfg)
	require.ErrorIs(t, err, context.Canceled)
	require.NoDirExists(t, created.Path)
	require.False(t, tuiTestBranchExists(t, source, "cancelled"))
	reg, err := registry.New()
	require.NoError(t, err)
	_, ok := reg.Get(created.Path)
	require.False(t, ok)
}

func TestHandoffDryRunSkipsIndexHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook fixture")
	}
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	hooks := t.TempDir()
	runTUITestGit(t, source, "config", "core.hooksPath", hooks)
	require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-index-change"), []byte("#!/bin/sh\ntouch hook-ran\n"), 0700))
	_, err = handoffCLI(t, "import", "--dry-run", file)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(source, "hook-ran"))
}

func TestHandoffIgnoredAdditionSurvivesReexport(t *testing.T) {
	source, file := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, ".gitignore"), []byte("ignored\n"), 0600))
	runTUITestGit(t, source, "add", ".gitignore")
	runTUITestGit(t, source, "commit", "-m", "ignore fixture")
	require.NoError(t, os.WriteFile(filepath.Join(source, "ignored"), []byte("carried"), 0600))
	runTUITestGit(t, source, "add", "-f", "ignored")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	bundle, err := worktree.ReadHandoff(t.Context(), source, file, &models.Config{})
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	created, err := worktree.New(git.NewWithContext(t.Context(), source), cfg).Create(t.Context(), bundle.CreateOptions("carry-ignored"))
	require.NoError(t, err)
	marker := filepath.Join(filepath.Dir(source), "hook-ran")
	if runtime.GOOS != "windows" {
		hooks := t.TempDir()
		runTUITestGit(t, source, "config", "core.hooksPath", hooks)
		require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-index-change"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700))
	}
	require.NoError(t, installHandoff(t.Context(), source, created, bundle, cfg))
	require.NoFileExists(t, marker)
	require.Equal(t, "ignored", strings.TrimSpace(runTUITestGitOutput(t, created.Path, "ls-files", "ignored")))
	require.Empty(t, runTUITestGitOutput(t, created.Path, "diff", "--cached", "--name-only"))
	require.Equal(t, "ignored", strings.TrimSpace(runTUITestGitOutput(t, created.Path, "diff", "--name-only")))
	reexport := filepath.Join(filepath.Dir(source), "again.kwt")
	_, omitted, err := worktree.ExportHandoff(t.Context(), created.Path, reexport, &models.Config{})
	require.NoError(t, err)
	require.Empty(t, omitted)
	_, err = worktree.ReadHandoff(t.Context(), source, reexport, &models.Config{})
	require.NoError(t, err)
}

func TestHandoffImportIgnoresGitDir(t *testing.T) {
	source, file := handoffFixture(t)
	other := newTUITestRepoAt(t, filepath.Join(filepath.Dir(source), "other"))
	runTUITestGit(t, other, "remote", "add", "origin", "https://github.com/example/other.git")
	require.Equal(t, runTUITestGitOutput(t, source, "rev-parse", "HEAD"), runTUITestGitOutput(t, other, "rev-parse", "HEAD"))
	runTUITestGit(t, source, "rm", "README.md")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	out, err := handoffCLI(t, "import", file, "carry-routed")
	require.NoError(t, err, out)
	require.NoError(t, os.Unsetenv("GIT_DIR"))
	require.True(t, tuiTestBranchExists(t, source, "carry-routed"))
	require.False(t, tuiTestBranchExists(t, other, "carry-routed"))
	listing := runTUITestGitOutput(t, source, "worktree", "list", "--porcelain")
	require.Contains(t, listing, "branch refs/heads/carry-routed")
}

func TestHandoffIgnoresInheritedObjectDirectories(t *testing.T) {
	source, file := handoffFixture(t)
	receiver := cloneHandoffReceiver(t, source)
	readme := filepath.Join(source, "README.md")
	require.NoError(t, os.WriteFile(readme, []byte("source only\n"), 0600))
	runTUITestGit(t, source, "commit", "-am", "source-only base")
	require.NoError(t, os.WriteFile(readme, []byte("edited\n"), 0600))
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)

	t.Chdir(receiver)
	for _, name := range []string{"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, filepath.Join(source, ".git", "objects"))
			_, err := handoffCLI(t, "import", "--dry-run", file)
			require.ErrorContains(t, err, "exact handoff base commit is not available locally")
		})
	}
}

func TestHandoffRejectsSparseDestination(t *testing.T) {
	source, file := handoffFixture(t)
	paths := []string{"in/one", "out/two"}
	for _, name := range paths {
		path := filepath.Join(source, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte("base\n"), 0600))
	}
	runTUITestGit(t, source, "add", "in", "out")
	runTUITestGit(t, source, "commit", "-m", "sparse fixture")
	receiver := cloneHandoffReceiver(t, source)
	for _, name := range paths {
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte("edited\n"), 0600))
	}
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)

	linked := filepath.Join(filepath.Dir(source), "linked")
	runTUITestGit(t, receiver, "worktree", "add", "-b", "linked", linked)
	check := func(name, root string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			t.Chdir(root)
			_, err := handoffCLI(t, "import", "--dry-run", file)
			require.ErrorContains(t, err, "sparse checkout")
			_, err = handoffCLI(t, "import", file, "carry")
			require.ErrorContains(t, err, "sparse checkout")
			require.False(t, tuiTestBranchExists(t, receiver, "carry"))
		})
	}
	runTUITestGit(t, linked, "sparse-checkout", "set", "in")
	check("sparse linked checkout", linked)
	runTUITestGit(t, linked, "sparse-checkout", "disable")
	runTUITestGit(t, receiver, "sparse-checkout", "set", "in")
	require.NoFileExists(t, filepath.Join(receiver, "out/two"))
	require.FileExists(t, filepath.Join(linked, "out/two"))
	check("sparse primary", receiver)
	check("full linked checkout with sparse primary", linked)
}

func TestHandoffFleetHeadUsesGitRouting(t *testing.T) {
	root := newShortTUITestRoot(t)
	first := newTUITestRepoAt(t, filepath.Join(root, "first"))
	second := newTUITestRepoAt(t, filepath.Join(root, "second"))
	require.NoError(t, os.WriteFile(filepath.Join(second, "different"), []byte("different"), 0600))
	runTUITestGit(t, second, "add", "different")
	runTUITestGit(t, second, "commit", "-m", "different")
	head := strings.TrimSpace(runTUITestGitOutput(t, second, "rev-parse", "HEAD"))
	t.Setenv("GIT_DIR", filepath.Join(second, ".git"))
	require.NoError(t, verifyMaterializedHead(t.Context(), first, &dashboard.FleetInfo{Branch: "test", RemoteHead: head}))
}

func TestHandoffCreationFinalizationFailure(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	bundle, err := worktree.ReadHandoff(t.Context(), source, file, &models.Config{})
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	wrapHandoffGit(t, `"$REAL_GIT" "$@"
status=$?
case " $* " in
  *" worktree add "*) if [ "$status" -eq 0 ]; then mv "$KWT_HOME/registry.json" "$KWT_HOME/registry.saved" && mkdir "$KWT_HOME/registry.json"; fi ;;
esac
exit "$status"`)
	_, err = materializeHandoff(t.Context(), source, "finalization-fails", bundle, cfg)
	require.Error(t, err)
	require.ErrorContains(t, err, "kwt remove")
	require.NoError(t, os.Remove(filepath.Join(os.Getenv("KWT_HOME"), "registry.json")))
	require.NoError(t, os.Rename(filepath.Join(os.Getenv("KWT_HOME"), "registry.saved"), filepath.Join(os.Getenv("KWT_HOME"), "registry.json")))
	listing := runTUITestGitOutput(t, source, "worktree", "list", "--porcelain")
	var checkout string
	for _, record := range strings.Split(listing, "\n\n") {
		if strings.Contains(record, "branch refs/heads/finalization-fails") {
			checkout = strings.TrimPrefix(strings.Split(record, "\n")[0], "worktree ")
		}
	}
	require.NotEmpty(t, checkout)
	require.DirExists(t, checkout)
	reported, _, ok := strings.Cut(strings.TrimPrefix(err.Error(), "handoff checkout preserved at "), ";")
	require.True(t, ok)
	reported, resolveErr := filepath.EvalSymlinks(reported)
	require.NoError(t, resolveErr)
	checkout, resolveErr = filepath.EvalSymlinks(checkout)
	require.NoError(t, resolveErr)
	require.Equal(t, checkout, reported)
}

func TestHandoffLiteralRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("trailing spaces are not portable on Windows")
	}
	source, file := handoffFixture(t)
	other := newTUITestRepoAt(t, source+" ")
	runTUITestGit(t, other, "remote", "add", "origin", "https://github.com/example/spaced.git")
	runTUITestGit(t, source, "rm", "README.md")
	runTUITestGit(t, other, "rm", "README.md")
	t.Chdir(other)
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	require.Contains(t, out, "example/spaced")
	_, err = handoffCLI(t, "import", "--dry-run", file)
	require.ErrorContains(t, err, "whitespace")
	_, err = handoffCLI(t, "import", file, "literal")
	require.ErrorContains(t, err, "whitespace")
	require.False(t, tuiTestBranchExists(t, other, "literal"))
	require.False(t, tuiTestBranchExists(t, source, "literal"))
}

func TestHandoffOnlyOmitted(t *testing.T) {
	source, file := handoffFixture(t)
	for _, name := range []string{"a", "two files"} {
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte("private contents"), 0600))
	}
	out, err := handoffCLI(t, "export", file)
	require.ErrorContains(t, err, "no tracked changes")
	require.Contains(t, out, `Omitted untracked file "a"`)
	require.Contains(t, out, `Omitted untracked file "two files"`)
	require.NotContains(t, out, "private contents")
	require.NoFileExists(t, file)
}

func TestHandoffPinnedProject(t *testing.T) {
	source, file := handoffFixture(t)
	require.NoError(t, config.RegisterProject(models.Project{Path: source, Repository: "github.com/upstream/shared"}))
	runTUITestGit(t, source, "rm", "README.md")
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	require.Contains(t, out, "github.com/upstream/shared")
	runTUITestGit(t, source, "remote", "set-url", "origin", "https://github.com/fork/other.git")
	_, err = handoffCLI(t, "import", "--dry-run", file)
	require.NoError(t, err)
	_, err = handoffCLI(t, "import", file, "pinned")
	require.NoError(t, err)
}

func TestHandoffRechecksProject(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	b, err := worktree.ReadHandoff(t.Context(), source, file, &models.Config{})
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	runTUITestGit(t, source, "remote", "set-url", "origin", "https://github.com/example/other.git")
	_, err = materializeHandoff(t.Context(), source, "changed", b, cfg)
	require.ErrorContains(t, err, "project")
	require.False(t, tuiTestBranchExists(t, source, "changed"))
}

func TestHandoffLinkedOriginMismatch(t *testing.T) {
	source, file := handoffFixture(t)
	linked := filepath.Join(filepath.Dir(source), "linked")
	runTUITestGit(t, source, "worktree", "add", "-b", "linked", linked)
	runTUITestGit(t, source, "config", "extensions.worktreeConfig", "true")
	runTUITestGit(t, source, "config", "--unset", "remote.origin.url")
	runTUITestGit(t, source, "config", "--worktree", "remote.origin.url", "https://github.com/example/other.git")
	runTUITestGit(t, linked, "config", "--worktree", "remote.origin.url", "https://github.com/example/handoff.git")
	runTUITestGit(t, linked, "rm", "README.md")
	t.Chdir(linked)
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	_, err = handoffCLI(t, "import", "--dry-run", file)
	require.ErrorContains(t, err, "project")
	_, err = handoffCLI(t, "import", file, "different")
	require.ErrorContains(t, err, "project")
	require.False(t, tuiTestBranchExists(t, source, "different"))
}

func wrapHandoffGit(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git wrapper")
	}
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	wrapper := t.TempDir()
	t.Setenv("REAL_GIT", gitPath)
	require.NoError(t, os.WriteFile(filepath.Join(wrapper, "git"), []byte("#!/bin/sh\n"+script+"\nexec \"$REAL_GIT\" \"$@\"\n"), 0700))
	t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestHandoffProtectedNames(t *testing.T) {
	source, file := handoffFixture(t)
	resetFleetCommandDeps(t)
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) {}
	require.NoError(t, config.SetGlobal("fleet.token_env", "CUSTOM_HANDOFF_TOKEN"))
	t.Setenv("CUSTOM_HANDOFF_TOKEN", "synthetic")
	t.Setenv("KWT_GITHUB_TOKEN", "synthetic")
	require.NoError(t, os.WriteFile(filepath.Join(source, ".gitattributes"), []byte("README.md filter=test\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("edited\n"), 0600))
	runTUITestGit(t, source, "config", "filter.test.clean", `if test -n "$CUSTOM_HANDOFF_TOKEN"; then touch "$KWT_HOME/leak"; fi; cat`)
	wrapHandoffGit(t, `if test -n "$CUSTOM_HANDOFF_TOKEN$KWT_FLEET_TOKEN$KWT_GITHUB_TOKEN"; then touch "$KWT_HOME/leak"; fi`)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"export", []string{"export", file}},
		{"preview", []string{"import", "--dry-run", file}},
		{"restore", []string{"import", file, "protected"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(os.Getenv("KWT_HOME"), "leak")
			_ = os.Remove(marker)
			out, err := handoffCLI(t, tc.args...)
			require.NoError(t, err, out)
			require.NoFileExists(t, marker)
		})
	}
}

func TestHandoffValidatesEmittedPatch(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	wrapHandoffGit(t, `case " $* " in
	*" diff "*" --binary "*) ln -s README.md link && "$REAL_GIT" add link || exit 1 ;;
esac`)
	_, err := handoffCLI(t, "export", file)
	require.ErrorContains(t, err, "symlink")
	require.NoFileExists(t, file)
}

func TestHandoffIndexLimit(t *testing.T) {
	_, file := handoffFixture(t)
	wrapHandoffGit(t, `case " $* " in
	*" ls-files -v "*) exec dd if=/dev/zero bs=1048576 count=65 2>/dev/null ;;
esac`)
	_, err := handoffCLI(t, "export", file)
	require.ErrorContains(t, err, "64 MiB")
	require.NoFileExists(t, file)
}

func TestHandoffDetectsUnexpectedRestoredContent(t *testing.T) {
	source, file := handoffFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(source, "README.md"), []byte("expected\n"), 0600))
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	wrapHandoffGit(t, `case " $* " in
	*" apply "*" --intent-to-add "*) "$REAL_GIT" "$@" || exit 1
		echo changed > README.md
		pwd > "$KWT_HOME/checkout"
		exit 0 ;;
esac`)
	_, err = handoffCLI(t, "import", file, "interrupted")
	require.Error(t, err)
	checkout, err := os.ReadFile(filepath.Join(os.Getenv("KWT_HOME"), "checkout"))
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(checkout)), "README.md"))
	require.NoError(t, err)
	require.Equal(t, "changed\n", string(data))
}

func TestHandoffImportGitVersion(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	for _, version := range []string{"2.41.0", "2.53.0.windows.2", "2.53.0.windows.3"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("FIXTURE_GIT_VERSION", version)
			wrapHandoffGit(t, `if test "$1" = version; then echo "git version $FIXTURE_GIT_VERSION"; exit 0; fi`)
			_, err := handoffCLI(t, "import", "--dry-run", file)
			if version == "2.53.0.windows.3" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "requires Git")
			}
		})
	}
}

func TestHandoffExportGitBaseline(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	// Git before 2.40 can read attributes from an index, but not a named tree.
	wrapHandoffGit(t, `case " $* " in
	*" check-attr "*" --source="*) exit 129 ;;
esac`)
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
}
