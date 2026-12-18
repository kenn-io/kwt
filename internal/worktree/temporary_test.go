package worktree

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	shared "go.kenn.io/kwt/worktree"
)

func TestExecTempDiscardPreservesChangedCheckout(t *testing.T) {
	for _, action := range []string{"commit", "attach", "lock", "replace", "symlink", "parent"} {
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
