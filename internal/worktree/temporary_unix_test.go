//go:build unix

package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

func TestExecTempSkipsSmudgeFilter(t *testing.T) {
	repo := NewTestRepository(t)
	require.NoError(t, os.WriteFile(filepath.Join(repo.Path, ".gitattributes"), []byte("README.md filter=probe\n"), 0600))
	require.NoError(t, repo.run("add", ".gitattributes"))
	require.NoError(t, repo.run("commit", "-m", "add filter attribute"))
	marker := filepath.Join(t.TempDir(), "filter-ran")
	script := filepath.Join(t.TempDir(), "filter")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho ran > '"+marker+"'\ncat\n"), 0700))
	require.NoError(t, repo.run("config", "filter.probe.smudge", script))
	checkout, err := CreateTemporary(t.Context(), git.New(repo.Path), "HEAD", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = checkout.Discard(context.WithoutCancel(t.Context()), nil) })
	require.NoFileExists(t, marker)
	data, err := os.ReadFile(filepath.Join(checkout.Path(), "README.md"))
	require.NoError(t, err)
	require.NotEmpty(t, data)
}

func TestExecTempCanceledCheckout(t *testing.T) {
	repo := NewTestRepository(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	ready := filepath.Join(t.TempDir(), "ready")
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \" $* \" in *\" reset --hard HEAD \"*) echo $$ > '" + ready + "'; exec sleep 30;; esac\nexec '" + realGit + "' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { _, err := CreateTemporary(ctx, git.New(repo.Path), "HEAD", nil); done <- err }()
	t.Cleanup(func() {
		if data, err := os.ReadFile(ready); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 10*time.Second, 10*time.Millisecond)
	cancel()
	err = <-done
	require.Error(t, err)
	require.NotContains(t, err.Error(), "left temporary checkout: ")
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.NotContains(t, gitOutput(t, repo.Path, "worktree", "list", "--porcelain"), "kwt-exec-")
}
