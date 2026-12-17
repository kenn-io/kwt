//go:build unix

package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

func TestExecTempCanceledCheckout(t *testing.T) {
	repo := NewTestRepository(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte("README.md filter=blocking\n"), 0600))
	require.NoError(t, repo.run("add", ".gitattributes"))
	require.NoError(t, repo.run("commit", "-m", "add filter attribute"))
	ready := filepath.Join(t.TempDir(), "ready")
	script := filepath.Join(t.TempDir(), "filter")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho $$ > '"+ready+"'\nexec sleep 30\n"), 0700))
	require.NoError(t, repo.run("config", "filter.blocking.smudge", script))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { _, err := CreateTemporary(ctx, git.New(repo.Path), "HEAD"); done <- err }()
	t.Cleanup(func() {
		if data, err := os.ReadFile(ready); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 10*time.Second, 10*time.Millisecond)
	cancel()
	err := <-done
	require.Error(t, err)
	require.Contains(t, err.Error(), "left temporary checkout: ")
	_, tail, ok := strings.Cut(err.Error(), "left temporary checkout: ")
	require.True(t, ok)
	path, _, ok := strings.Cut(tail, ": ")
	require.True(t, ok)
	require.DirExists(t, path)
	require.Contains(t, gitOutput(t, repo.Path, "worktree", "list", "--porcelain"), "worktree "+filepath.ToSlash(path)+"\n")
}
