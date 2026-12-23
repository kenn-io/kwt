package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	managed "go.kenn.io/kit/git/managed"
	gitadapter "go.kenn.io/kwt/internal/git"
)

// shimGit puts script in front of the real Git, which it can run as "$REAL_GIT".
func shimGit(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the Git shim is a POSIX shell script")
	}
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	shim := t.TempDir()
	script = "#!/bin/sh\nREAL_GIT=\"" + realGit + "\"\n" + script + "exec \"$REAL_GIT\" \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o755))
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Git before 2.31 rejects `worktree list --expire`. Default-base selection must
// stay within kwt's documented Git 2.20 baseline.
func rejectWorktreeListExpire(t *testing.T) {
	t.Helper()
	shimGit(t, `if [ "$1" = worktree ] && [ "$2" = list ]; then
  for arg in "$@"; do
    if [ "$arg" = --expire ]; then echo "error: unknown option 'expire'" >&2; exit 129; fi
  done
fi
`)
}

// Git before 2.29 rejects `fetch --no-write-fetch-head`.
func rejectNoWriteFetchHead(t *testing.T) {
	t.Helper()
	shimGit(t, `for arg in "$@"; do
  if [ "$arg" = --no-write-fetch-head ]; then echo "error: unknown option 'no-write-fetch-head'" >&2; exit 129; fi
done
`)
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

			base, err := defaultWorktreeBase(t.Context(), repository, execution)

			require.NoError(t, err)
			require.Equal(t, "refs/heads/trunk", base)
		})
	}
}

// newRepositoryBehindOrigin returns a repository whose origin has a newer
// default-branch commit, and that commit.
func newRepositoryBehindOrigin(t *testing.T) (repo *TestRepository, origin, head string) {
	t.Helper()
	repo = NewTestRepository(t)
	origin = filepath.Join(t.TempDir(), "origin")
	gitOutput(t, repo.Path, "clone", repo.Path, origin)
	gitOutput(t, repo.Path, "remote", "add", "origin", origin)
	commitTestFile(t, origin, "newer.txt", "newer\n", "Advance origin")
	return repo, origin, gitOutput(t, origin, "rev-parse", "HEAD")
}

func captureStderr(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	file, err := os.Create(path)
	require.NoError(t, err)
	original := os.Stderr
	os.Stderr = file
	t.Cleanup(func() { os.Stderr = original; require.NoError(t, file.Close()) })
	return func() string {
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(content)
	}
}

func TestNewBranchFetchKeepsCallerFetchState(t *testing.T) {
	for _, version := range []string{"current", "before-git-2.29"} {
		t.Run(version, func(t *testing.T) {
			repo, origin, want := newRepositoryBehindOrigin(t)
			gitOutput(t, origin, "tag", "release-new")
			gitOutput(t, origin, "branch", "review", "HEAD~1")
			gitOutput(t, repo.Path, "fetch", "--no-tags", "origin", "review")
			reviewed := gitOutput(t, repo.Path, "rev-parse", "FETCH_HEAD")
			if version != "current" {
				rejectNoWriteFetchHead(t)
			}
			stderr := captureStderr(t)
			path := filepath.Join(t.TempDir(), "topic")

			require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: path, Branch: "topic", NewBranch: true}))

			assert.Equal(t, want, gitOutput(t, path, "rev-parse", "HEAD"))
			assert.Equal(t, reviewed, gitOutput(t, repo.Path, "rev-parse", "FETCH_HEAD"))
			assert.Empty(t, gitOutput(t, repo.Path, "tag", "--list"))
			assert.Equal(t, want+" refs/kwt/origin/default",
				gitOutput(t, repo.Path, "for-each-ref", "--format=%(objectname) %(refname)", "refs/kwt"))
			assert.Empty(t, stderr())
		})
	}
}

func TestNewBranchRejectsExistingBranchBeforeFetching(t *testing.T) {
	repo, _, _ := newRepositoryBehindOrigin(t)

	err := createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: filepath.Join(t.TempDir(), "main"), Branch: "main", NewBranch: true})

	require.ErrorIs(t, err, managed.ErrBranchAlreadyExists)
	assert.Empty(t, gitOutput(t, repo.Path, "for-each-ref", "refs/kwt"))
}

func TestNewBranchStartsAtCommitItsOwnFetchReturned(t *testing.T) {
	repo, _, want := newRepositoryBehindOrigin(t)
	other := filepath.Join(t.TempDir(), "other")
	gitOutput(t, repo.Path, "clone", repo.Path, other)
	commitTestFile(t, other, "other.txt", "other\n", "Another origin")
	// Another kwt refreshes the shared ref just after this call's fetch.
	shimGit(t, `if [ "$1" = fetch ]; then
  "$REAL_GIT" "$@" || exit
  exec "$REAL_GIT" fetch --quiet "`+other+`" +HEAD:refs/kwt/origin/default
fi
`)
	path := filepath.Join(t.TempDir(), "topic")

	require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: path, Branch: "topic", NewBranch: true}))

	assert.Equal(t, want, gitOutput(t, path, "rev-parse", "HEAD"))
}

func TestNewBranchIgnoresDirectoryNamedOrigin(t *testing.T) {
	repo := NewTestRepository(t)
	want := gitOutput(t, repo.Path, "rev-parse", "main")
	directory := filepath.Join(repo.Path, "origin")
	gitOutput(t, repo.Path, "clone", repo.Path, directory)
	commitTestFile(t, directory, "unrelated.txt", "unrelated\n", "Unrelated")
	stderr := captureStderr(t)
	path := filepath.Join(t.TempDir(), "topic")

	require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: path, Branch: "topic", NewBranch: true}))

	assert.Equal(t, want, gitOutput(t, path, "rev-parse", "HEAD"))
	assert.Empty(t, stderr(), "a repository without origin has no fetch to report")
}

func TestNewBranchUsesPrimaryBranchDespiteSameNamedTag(t *testing.T) {
	repo := NewTestRepository(t)
	gitOutput(t, repo.Path, "branch", "-m", "main", "trunk")
	want := gitOutput(t, repo.Path, "rev-parse", "HEAD")
	gitOutput(t, repo.Path, "tag", "trunk")
	gitOutput(t, repo.Path, "checkout", "-b", "heads/trunk")
	commitTestFile(t, repo.Path, "decoy.txt", "decoy\n", "Decoy")
	gitOutput(t, repo.Path, "checkout", "refs/heads/trunk", "--")
	gitOutput(t, repo.Path, "symbolic-ref", "HEAD", "refs/heads/trunk")
	path := filepath.Join(t.TempDir(), "topic")

	require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: path, Branch: "topic", NewBranch: true}))

	assert.Equal(t, want, gitOutput(t, path, "rev-parse", "HEAD"))
}

func TestNewBranchReportsFailedFetchAndBase(t *testing.T) {
	for _, tt := range []struct{ name, url, reason string }{
		{name: "missing repository", url: filepath.Join(t.TempDir(), "missing"), reason: "does not appear to be a git repository"},
		{name: "ssh", url: "ssh://example.invalid/repo.git", reason: "Connection refused"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := NewTestRepository(t)
			want := gitOutput(t, repo.Path, "rev-parse", "main")
			gitOutput(t, repo.Path, "remote", "add", "origin", tt.url)
			// The test harness allows only local transports; this ssh is a stub.
			t.Setenv("GIT_ALLOW_PROTOCOL", "file:ssh")
			gitOutput(t, repo.Path, "config", "core.sshCommand", "echo 'ssh: Connection refused' >&2; exit 255; :")
			stderr := captureStderr(t)
			path := filepath.Join(t.TempDir(), "topic")

			require.NoError(t, createForTest(t, gitadapter.New(repo.Path), CreateOptions{Path: path, Branch: "topic", NewBranch: true}))

			assert.Equal(t, want, gitOutput(t, path, "rev-parse", "HEAD"))
			message := stderr()
			assert.Equal(t, 1, strings.Count(message, "\n"), message)
			assert.Contains(t, message, tt.reason)
			assert.Contains(t, message, "local main")
		})
	}
}

func TestNewBranchInRepositoryWithoutCommits(t *testing.T) {
	for _, remote := range []string{"", "empty"} {
		t.Run("origin="+remote, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "repo")
			gitOutput(t, t.TempDir(), "init", "-b", "main", path)
			if remote != "" {
				origin := filepath.Join(t.TempDir(), "origin.git")
				gitOutput(t, path, "init", "--bare", origin)
				gitOutput(t, path, "remote", "add", "origin", origin)
			}
			stderr := captureStderr(t)

			err := createForTest(t, gitadapter.New(path), CreateOptions{Path: filepath.Join(t.TempDir(), "topic"), Branch: "topic", NewBranch: true})

			require.EqualError(t, err, "this repository has no commits yet; make a first commit, then run kwt add again")
			assert.Empty(t, stderr())
		})
	}
}

func TestFetchDefaultBranchGivesUpOnSilentOrigin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		silent := func(ctx context.Context, args ...string) ([]byte, error) {
			if args[0] != "fetch" {
				return []byte("https://example.com/team/project.git\n"), nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}

		commit, err := fetchDefaultBranch(t.Context(), silent)

		require.EqualError(t, err, "no result after 30s")
		require.Empty(t, commit)
		require.NoError(t, t.Context().Err())
	})
}
