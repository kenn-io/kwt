package worktree

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

func TestExecTempDiscardPreservesChangedCheckout(t *testing.T) {
	for _, action := range []string{"commit", "attach", "lock", "replace", "symlink", "parent", "nested"} {
		t.Run(action, func(t *testing.T) {
			if action == "symlink" && runtime.GOOS == "windows" {
				t.Skip("symlinks can require privileges")
			}
			repo := NewTestRepository(t)
			t.Setenv("TMPDIR", t.TempDir())
			t.Setenv("TMP", os.Getenv("TMPDIR"))
			t.Setenv("TEMP", os.Getenv("TMPDIR"))
			checkout, err := CreateTemporary(t.Context(), git.New(repo.Path), "HEAD")
			require.NoError(t, err)
			path := checkout.Path()
			local := &TestRepository{Path: path, t: t}
			switch action {
			case "commit":
				require.NoError(t, local.run("commit", "--allow-empty", "-m", "keep"))
			case "attach":
				require.NoError(t, local.run("checkout", "-b", "kept"))
			case "lock":
				require.NoError(t, local.run("worktree", "lock", path))
			case "nested":
				require.NoError(t, local.run("worktree", "add", "--detach", filepath.Join(path, "nested")))
			case "parent":
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "extra"), nil, 0600))
			case "replace", "symlink":
				require.NoError(t, os.Rename(path, path+".old"))
				if action == "symlink" {
					require.NoError(t, os.Symlink(path+".old", path))
				} else {
					require.NoError(t, os.Mkdir(path, 0700))
					require.NoError(t, os.Rename(filepath.Join(path+".old", ".git"), filepath.Join(path, ".git")))
				}
			}
			err = checkout.Discard(t.Context())
			require.Error(t, err)
			if action == "parent" {
				require.Contains(t, err.Error(), "left temporary directory: "+filepath.Dir(path))
				require.NoDirExists(t, path)
				require.FileExists(t, filepath.Join(filepath.Dir(path), "extra"))
				return
			}
			require.Contains(t, err.Error(), "left temporary checkout: "+path)
			switch action {
			case "commit":
				var condition *shared.ConditionError
				require.ErrorAs(t, err, &condition)
				require.Equal(t, shared.ReasonHeadChanged, condition.Reason)
			case "attach":
				require.Contains(t, err.Error(), "HEAD is no longer detached")
			case "lock":
				require.Contains(t, err.Error(), "locked")
			case "nested":
				require.Contains(t, err.Error(), filepath.Join(path, "nested"))
				require.DirExists(t, filepath.Join(path, "nested"))
			case "symlink":
				require.Contains(t, err.Error(), "symlink")
			}
			if action == "symlink" {
				target, err := os.Readlink(path)
				require.NoError(t, err)
				require.Equal(t, path+".old", target)
				require.DirExists(t, target)
			} else {
				require.DirExists(t, path)
			}
			if action == "attach" {
				require.NoError(t, repo.run("show-ref", "--verify", "refs/heads/kept"))
			}
		})
	}
}

func TestExecTempDiscardWaitsForConcurrentCreation(t *testing.T) {
	repo := NewTestRepository(t)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	t.Setenv("TEMP", os.Getenv("TMPDIR"))
	checkout, err := CreateTemporary(t.Context(), git.New(repo.Path), "HEAD")
	require.NoError(t, err)
	path := checkout.Path()

	gitDir := filepath.Join(repo.Path, ".git")
	lock := flock.New(filepath.Join(gitDir, "kwt-worktree-create.lock"), flock.SetPermissions(0o600))
	require.NoError(t, lock.Lock())
	record := filepath.Join(gitDir, "kwt-worktree-create.path")
	require.NoError(t, os.WriteFile(record, []byte(filepath.Join(t.TempDir(), "other")), 0o600))
	t.Cleanup(func() {
		_ = os.Remove(record)
		_ = lock.Unlock()
	})

	sawWait := make(chan struct{})
	released := make(chan struct{})
	var once sync.Once
	checkout.onCreationWait = func() {
		once.Do(func() {
			close(sawWait)
			<-released
		})
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- checkout.Discard(t.Context())
	}()

	<-sawWait
	require.NoError(t, os.Remove(record))
	require.NoError(t, lock.Unlock())
	close(released)

	require.NoError(t, <-errCh)
	require.NoDirExists(t, path)
	require.NoDirExists(t, filepath.Dir(path))
}
