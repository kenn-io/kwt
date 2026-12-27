package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitadapter "go.kenn.io/kwt/internal/git"
)

// Git before 2.31 rejects `worktree list --expire`. Default-base selection must
// stay within kwt's documented Git 2.20 baseline.
func rejectWorktreeListExpire(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the Git shim is a POSIX shell script")
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shim := t.TempDir()
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = worktree ] && [ \"$2\" = list ]; then\n" +
		"  for arg in \"$@\"; do\n" +
		"    if [ \"$arg\" = --expire ]; then echo \"error: unknown option \\`expire'\" >&2; exit 129; fi\n" +
		"  done\n" +
		"fi\n" +
		"exec \"" + realGit + "\" \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755))
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestDefaultWorktreeBaseUsesPrimaryBranch(t *testing.T) {
	for _, layout := range []string{"checkout-before-git-2.31", "bare"} {
		t.Run(layout, func(t *testing.T) {
			repo := NewTestRepository(t)
			gitOutput(t, repo.Path, "branch", "-m", "main", "trunk")
			path := repo.Path
			if layout == "bare" {
				path = filepath.Join(t.TempDir(), "repo.git")
				gitOutput(t, repo.Path, "clone", "--bare", repo.Path, path)
				gitOutput(t, path, "remote", "remove", "origin")
			} else {
				rejectWorktreeListExpire(t)
			}
			execution, err := gitadapter.New(path).WorktreeExecution(nil, nil)
			require.NoError(t, err)
			repository, err := gitadapter.OpenWorktrees(t.Context(), execution)
			require.NoError(t, err)

			base, _, err := defaultWorktreeBase(t.Context(), repository, execution, func(string) {})

			require.NoError(t, err)
			require.Equal(t, "refs/heads/trunk", base)
		})
	}
}

// The new worktree runs setup commands and hooks as reviewed code.
func TestDefaultWorktreeBaseSkipsAnUnreviewedMain(t *testing.T) {
	repo := NewTestRepository(t)
	gitOutput(t, repo.Path, "branch", "-m", "main", "develop")
	fork := filepath.Join(t.TempDir(), "fork")
	gitOutput(t, repo.Path, "clone", repo.Path, fork)
	gitOutput(t, fork, "switch", "-c", "main")
	commitTestFile(t, fork, "theirs.txt", "theirs", "Contribute")
	gitOutput(t, repo.Path, "remote", "add", "origin", filepath.Join(t.TempDir(), "missing"))
	gitOutput(t, repo.Path, "remote", "add", "fork", fork)
	gitOutput(t, repo.Path, "fetch", "fork")
	review := filepath.Join(t.TempDir(), "review")
	require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: review, Branch: "main", Source: "fork/main"}))
	add := func(branch string) string {
		path := filepath.Join(t.TempDir(), branch)
		require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: path, Branch: branch, NewBranch: true}))
		return gitOutput(t, path, "rev-parse", "HEAD")
	}

	assert.Equal(t, gitOutput(t, repo.Path, "rev-parse", "develop"), add("before"))

	_, err := gitadapter.RestoreReviewedCheckout(t.Context(), review, nil)
	require.NoError(t, err)
	assert.Equal(t, gitOutput(t, fork, "rev-parse", "main"), add("after"), "opening it is the review")
}

func TestDefaultBranchFetchIsPrivateToEachCall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Git shim is a POSIX shell script")
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	// Each fetch is followed at once by another caller's, from another origin.
	// Git before 2.29 also rejects --no-write-fetch-head.
	shim := t.TempDir()
	script := `#!/bin/sh
if [ "$1" = fetch ]; then
  if [ "$2" = --no-write-fetch-head ] && [ -n "$OLD_GIT" ]; then exit 129; fi
  "$REAL_GIT" "$@" || exit
  exec "$REAL_GIT" fetch --quiet --no-write-fetch-head "$OTHER_ORIGIN" +HEAD:refs/kwt/origin/default
fi
exec "$REAL_GIT" "$@"
`
	require.NoError(t, os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755))
	for name, old := range map[string]string{"current": "", "before-git-2.29": "1"} {
		t.Run(name, func(t *testing.T) {
			repo := NewTestRepository(t)
			origin, other := filepath.Join(t.TempDir(), "origin"), filepath.Join(t.TempDir(), "other")
			for _, path := range []string{origin, other} {
				gitOutput(t, repo.Path, "clone", repo.Path, path)
				commitTestFile(t, path, "newer.txt", path, "Advance")
			}
			gitOutput(t, origin, "tag", "release-new")
			gitOutput(t, origin, "branch", "review", "HEAD~1")
			gitOutput(t, repo.Path, "remote", "add", "origin", origin)
			gitOutput(t, repo.Path, "fetch", "--no-tags", "origin", "review")
			reviewed := gitOutput(t, repo.Path, "rev-parse", "FETCH_HEAD")
			t.Setenv("REAL_GIT", realGit)
			t.Setenv("OTHER_ORIGIN", other)
			t.Setenv("OLD_GIT", old)
			t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
			path := filepath.Join(t.TempDir(), "topic")

			require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: path, Branch: "topic", NewBranch: true}))

			want := gitOutput(t, origin, "rev-parse", "HEAD")
			assert.Equal(t, want, gitOutput(t, path, "rev-parse", "HEAD"))
			assert.Equal(t, want, gitOutput(t, repo.Path, "config", "branch.topic.kwtbase"), "removal relies on this record")
			assert.Equal(t, reviewed, gitOutput(t, repo.Path, "rev-parse", "FETCH_HEAD"))
			assert.Empty(t, gitOutput(t, repo.Path, "tag", "--list"))
		})
	}
}

func TestFetchFailureNamesTheCauseWithoutALogin(t *testing.T) {
	for stderr, want := range map[string]string{
		"fatal: could not read Password for 'https://secret@example.com': terminal prompts disabled\n": "fatal: could not read Password for 'https://xxxxx@example.com': terminal prompts disabled",
		"Permission denied (publickey).\nfatal: Could not read from remote repository.\n":              "Permission denied (publickey).",
		"": "exit status 128",
	} {
		err := &gitcmd.GitError{Args: []string{"fetch", "origin"}, Stderr: stderr, Err: errors.New("exit status 128")}
		assert.Equal(t, want, fetchFailure(err))
	}
}
