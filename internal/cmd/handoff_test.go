package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/worktree"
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

func handoffCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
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
	path, err := materializeHandoff(t.Context(), source, "carry", checked)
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
