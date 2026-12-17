package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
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

func TestHandoffExportIgnoresInvalidConfig(t *testing.T) {
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("KWT_HOME"), "config.toml"), []byte("invalid = ["), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(source, ".kwt.toml"), []byte("invalid = ["), 0600))
	out, err := handoffCLI(t, "export", file)
	require.NoError(t, err, out)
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

func TestHandoffApplyFailureRollsBack(t *testing.T) {
	resetFleetCommandDeps(t)
	var calls int
	publishFleetBestEffortForCommand = func(*cobra.Command, *models.Config) { calls++ }
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	bundle, err := worktree.ReadHandoff(t.Context(), source, file)
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	created, err := worktree.New(git.NewWithContext(t.Context(), source), cfg).Create(t.Context(), worktree.CreateOptions{Branch: "apply-fails", HandoffBase: bundle.Base})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(created.Path, "README.md"), []byte("conflicting content"), 0600))
	err = installHandoff(t.Context(), source, created, bundle)
	require.ErrorContains(t, err, "handoff import")
	require.NoDirExists(t, created.Path)
	require.False(t, tuiTestBranchExists(t, source, "apply-fails"))
	reg, err := registry.New()
	require.NoError(t, err)
	_, ok := reg.Get(created.Path)
	require.False(t, ok)
	require.Zero(t, calls)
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
	runTUITestGit(t, source, "add", ".")
	runTUITestGit(t, source, "commit", "-m", "fixture")
	base := strings.TrimSpace(runTUITestGitOutput(t, source, "rev-parse", "HEAD"))
	write("binary", "first")
	write("added", "staged secret")
	runTUITestGit(t, source, "add", "binary", "added")
	write("binary", "new\x00value")
	write("added", "final secret")
	write("omitted", "private")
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
	checked, err := worktree.ReadHandoff(t.Context(), source, file)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, []byte("replacement"), 0600))
	cfg, err := config.Load()
	require.NoError(t, err)
	path, err := materializeHandoff(t.Context(), source, "carry", checked, cfg)
	require.NoError(t, err)
	require.Equal(t, base, strings.TrimSpace(runTUITestGitOutput(t, path, "rev-parse", "HEAD")))
	require.Empty(t, runTUITestGitOutput(t, path, "diff", "--cached", "--name-only"))
	for name, want := range map[string]string{"binary": "new\x00value", "added": "final secret"} {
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
	bundle, err := worktree.ReadHandoff(t.Context(), source, file)
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	m := worktree.New(git.NewWithContext(t.Context(), source), cfg)
	created, err := m.Create(t.Context(), worktree.CreateOptions{Branch: "cancelled", HandoffBase: bundle.Base})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = installHandoff(ctx, source, created, bundle)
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
	bundle, err := worktree.ReadHandoff(t.Context(), source, file)
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	created, err := worktree.New(git.NewWithContext(t.Context(), source), cfg).Create(t.Context(), worktree.CreateOptions{Branch: "carry-ignored", HandoffBase: bundle.Base})
	require.NoError(t, err)
	marker := filepath.Join(filepath.Dir(source), "hook-ran")
	if runtime.GOOS != "windows" {
		hooks := t.TempDir()
		runTUITestGit(t, source, "config", "core.hooksPath", hooks)
		require.NoError(t, os.WriteFile(filepath.Join(hooks, "post-index-change"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700))
	}
	require.NoError(t, installHandoff(t.Context(), source, created, bundle))
	require.NoFileExists(t, marker)
	require.Equal(t, "ignored", strings.TrimSpace(runTUITestGitOutput(t, created.Path, "ls-files", "ignored")))
	require.Empty(t, runTUITestGitOutput(t, created.Path, "diff", "--cached", "--name-only"))
	require.Equal(t, "ignored", strings.TrimSpace(runTUITestGitOutput(t, created.Path, "diff", "--name-only")))
	reexport := filepath.Join(filepath.Dir(source), "again.kwt")
	_, omitted, err := worktree.ExportHandoff(t.Context(), created.Path, reexport)
	require.NoError(t, err)
	require.Empty(t, omitted)
	_, err = worktree.ReadHandoff(t.Context(), source, reexport)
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
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git wrapper")
	}
	source, file := handoffFixture(t)
	runTUITestGit(t, source, "rm", "README.md")
	_, err := handoffCLI(t, "export", file)
	require.NoError(t, err)
	bundle, err := worktree.ReadHandoff(t.Context(), source, file)
	require.NoError(t, err)
	cfg, err := config.Load()
	require.NoError(t, err)
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	wrapper := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
%s "$@"
status=$?
case " $* " in
  *" worktree add "*) if [ "$status" -eq 0 ]; then mv "$KWT_HOME/registry.json" "$KWT_HOME/registry.saved" && mkdir "$KWT_HOME/registry.json"; fi ;;
esac
exit "$status"
`, gitPath)
	require.NoError(t, os.WriteFile(filepath.Join(wrapper, "git"), []byte(script), 0700))
	t.Setenv("PATH", wrapper+string(os.PathListSeparator)+os.Getenv("PATH"))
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
