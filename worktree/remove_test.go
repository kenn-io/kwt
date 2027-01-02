package worktree_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/worktree"
)

func removalFixture(t *testing.T) (string, *worktree.Repository, worktree.RemovalRequest) {
	t.Helper()
	root, path := fixture(t)
	repo := open(t, root, kwtPolicy())
	generation, err := repo.EnsureIdentity(t.Context(), path, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	return root, repo, worktree.RemovalRequest{
		Path: path, Authority: worktree.MatchingIdentity, Identity: worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation},
		Conditions: &worktree.RemovalConditions{ExpectedGitDir: git(t, path, "rev-parse", "--absolute-git-dir"), Generation: generation, Head: git(t, path, "rev-parse", "HEAD"), Branch: "topic", RequireClean: true},
	}
}

func TestRemovalRevalidatesConditionsInsideClaim(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"generation", "head", "backlink", "branch", "repository", "upstream repository", "upstream branch", "staged", "ignored", "nested"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			root, repo, req := removalFixture(t)
			git(t, root, "remote", "add", "origin", "https://example.com/team/project.git")
			git(t, root, "remote", "add", "source", "https://example.com/team/source.git")
			git(t, req.Path, "config", "branch.topic.remote", "source")
			git(t, req.Path, "config", "branch.topic.merge", "refs/heads/topic")
			req.Conditions.RepositoryIdentity = "example.com/team/project"
			req.Conditions.UpstreamRepository = "example.com/team/source"
			req.Conditions.UpstreamBranch = "topic"
			req.Conditions.MatchRepositoryIdentity = func(remote, expected string) bool { return remote == "https://"+expected+".git" }
			reason := worktree.ReasonGenerationChanged
			req.Claim = func(_ context.Context, preflight func() error, remove func() (worktree.RemovalResult, error)) (bool, error) {
				require.NoError(t, preflight())
				require.NoError(t, preflight())
				switch kind {
				case "generation":
					require.NoError(t, os.WriteFile(filepath.Join(req.Conditions.ExpectedGitDir, "kwt-generation"), []byte(strings.Repeat("0", 32)), 0o600))
				case "head":
					git(t, req.Path, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "--allow-empty", "-m", "changed")
					reason = worktree.ReasonHeadChanged
				case "backlink":
					require.NoError(t, os.WriteFile(filepath.Join(req.Path, ".git"), []byte("gitdir: "+filepath.Join(root, ".git")+"\n"), 0o600))
					reason = worktree.ReasonBacklinkChanged
				case "branch":
					git(t, req.Path, "checkout", "-b", "replacement")
					reason = worktree.ReasonBranchChanged
				case "repository":
					git(t, req.Path, "remote", "set-url", "origin", "https://example.com/team/replaced.git")
					reason = worktree.ReasonRepositoryChanged
				case "upstream repository":
					git(t, req.Path, "remote", "set-url", "source", "https://example.com/team/replaced.git")
					reason = worktree.ReasonUpstreamRepositoryChanged
				case "upstream branch":
					git(t, req.Path, "config", "branch.topic.merge", "refs/heads/changed")
					reason = worktree.ReasonUpstreamBranchChanged
				case "staged":
					require.NoError(t, os.WriteFile(filepath.Join(req.Path, "staged.txt"), []byte("keep"), 0o600))
					git(t, req.Path, "add", "staged.txt")
					reason = worktree.ReasonDirty
				case "ignored":
					require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte("ignored.txt\n"), 0o600))
					require.NoError(t, os.WriteFile(filepath.Join(req.Path, "ignored.txt"), []byte("keep"), 0o600))
					reason = worktree.ReasonDirty
				case "nested":
					nestWorktree(t, root, filepath.Join(req.Path, "nested"))
					reason = worktree.ReasonNestedWorktree
				}
				_, err := remove()
				return true, err
			}
			req.Conditions.IncludeIgnored = true
			result, err := repo.Remove(t.Context(), req)
			var condition *worktree.ConditionError
			require.ErrorAs(t, err, &condition)
			require.Equal(t, reason, condition.Reason)
			require.True(t, result.Claimed)
			require.False(t, result.CheckoutRemoved)
			require.Equal(t, req.Path, result.Remaining.Path)
			require.DirExists(t, req.Path)
			require.DirExists(t, req.Conditions.ExpectedGitDir)
		})
	}
}

func TestRemovalClaimAndBranchOwnership(t *testing.T) {
	t.Parallel()
	root, repo, req := removalFixture(t)
	req.DeleteObservedBranch = true
	var escaped func() (worktree.RemovalResult, error)
	req.Claim = func(_ context.Context, preflight func() error, remove func() (worktree.RemovalResult, error)) (bool, error) {
		escaped = remove
		require.NoError(t, preflight())
		_, cleanupErr := remove()
		require.NoError(t, cleanupErr)
		require.NoDirExists(t, req.Path)
		_, cleanupErr = remove()
		require.Error(t, cleanupErr)
		return true, nil
	}
	result, err := repo.Remove(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.Claimed)
	require.True(t, result.CheckoutRemoved)
	require.True(t, result.RegistrationRemoved)
	require.Equal(t, []string{"topic"}, result.BranchesRemoved)
	_, expiredErr := escaped()
	require.Error(t, expiredErr)
	_, err = testGitRunner().Output(t.Context(), root, "show-ref", "--verify", "refs/heads/topic")
	require.Error(t, err)
}

func TestRemovalConditionsWithoutGeneration(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	repo := open(t, root, kwtPolicy())
	req := worktree.RemovalRequest{Path: path, Conditions: &worktree.RemovalConditions{Branch: "other"}}
	_, err := repo.Remove(t.Context(), req)
	var condition *worktree.ConditionError
	require.ErrorAs(t, err, &condition)
	require.Equal(t, worktree.ReasonBranchChanged, condition.Reason)
	require.DirExists(t, path)
	req.Conditions.Branch = "topic"
	req.Conditions.ExpectedGitDir = git(t, path, "rev-parse", "--absolute-git-dir")
	result, err := repo.Remove(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.CheckoutRemoved)
	require.True(t, result.RegistrationRemoved)
	require.NoDirExists(t, path)
}

func TestRemovalDoesNothingWhenClaimWasReplaced(t *testing.T) {
	t.Parallel()
	_, repo, req := removalFixture(t)
	req.Claim = func(_ context.Context, _ func() error, _ func() (worktree.RemovalResult, error)) (bool, error) {
		return false, nil
	}
	result, err := repo.Remove(t.Context(), req)
	require.NoError(t, err)
	require.False(t, result.Claimed)
	require.False(t, result.CheckoutRemoved)
	require.DirExists(t, req.Path)
}

func TestExactRemovalPreservesRecordedSymlink(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	repo := open(t, root, kwtPolicy())
	alias := filepath.Join(t.TempDir(), "recorded")
	if err := os.Symlink(path, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	before := git(t, root, "worktree", "list", "--porcelain")
	refs := git(t, root, "show-ref")
	result, err := repo.Remove(t.Context(), worktree.RemovalRequest{Path: alias, Authority: worktree.ExactRegisteredPath, Force: true, Branches: []managed.BranchRemoval{{Name: "topic", Force: true}}})
	require.NoError(t, err)
	require.Equal(t, worktree.PreserveSymlinkTarget, result.Disposition)
	require.False(t, result.CheckoutRemoved)
	info, err := os.Lstat(alias)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	require.DirExists(t, path)
	require.Equal(t, before, git(t, root, "worktree", "list", "--porcelain"))
	require.Equal(t, refs, git(t, root, "show-ref"))
	result, err = repo.Remove(t.Context(), worktree.RemovalRequest{Path: path, Authority: worktree.ExactRegisteredPath})
	require.NoError(t, err)
	require.True(t, result.CheckoutRemoved)
}

func TestForceRemovalRetainsIdentityGuard(t *testing.T) {
	t.Parallel()
	_, repo, req := removalFixture(t)
	req.Force = true
	req.Conditions = nil
	req.Identity.Value = strings.Repeat("f", 32)
	require.NoError(t, os.WriteFile(filepath.Join(req.Path, "untracked"), []byte("keep"), 0o600))
	_, err := repo.Remove(t.Context(), req)
	require.Error(t, err)
	require.FileExists(t, filepath.Join(req.Path, "untracked"))
}

// status.showUntrackedFiles=no also hides untracked files from the check that
// makes "git worktree remove" refuse a dirty checkout.
func TestRemovalRefusesUntrackedFilesHiddenByGitConfig(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"repository", "environment"} {
		for _, customGit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/custom git=%t", source, customGit), func(t *testing.T) {
				t.Parallel()
				root, path := fixture(t)
				runner := testGitRunner()
				if source == "repository" {
					git(t, root, "config", "status.showUntrackedFiles", "no")
				} else {
					// "git -c" passes its settings to child processes this way.
					runner = runner.WithEnv(append(os.Environ(), "GIT_CONFIG_PARAMETERS='status.showUntrackedFiles=no'"))
					runner.StripEnv = false
				}
				opts := worktree.RepositoryOptions{Path: root, Runner: runner}
				if customGit {
					opts.RunGit = func(ctx context.Context, r gitcmd.Runner, dir string, args ...string) ([]byte, error) {
						return r.Output(ctx, dir, args...)
					}
				}
				coordinator, err := worktree.NewCoordinator(kwtPolicy())
				require.NoError(t, err)
				repo, err := coordinator.Open(t.Context(), opts)
				require.NoError(t, err)
				untracked := filepath.Join(path, "nested", "untracked")
				require.NoError(t, os.Mkdir(filepath.Dir(untracked), 0o700))
				require.NoError(t, os.WriteFile(untracked, []byte("keep"), 0o600))
				req := worktree.RemovalRequest{Path: path, DeferNativePreflight: true, DeleteObservedBranch: true, ForceObservedBranch: true}

				result, err := repo.Remove(t.Context(), req)

				require.ErrorContains(t, err, "contains modified or untracked files")
				require.False(t, result.CheckoutRemoved)
				require.False(t, result.RegistrationRemoved)
				require.FileExists(t, untracked)
				require.NotEmpty(t, git(t, root, "rev-parse", "refs/heads/topic"))

				require.NoError(t, os.RemoveAll(filepath.Dir(untracked)))
				result, err = repo.Remove(t.Context(), req)
				require.NoError(t, err)
				require.True(t, result.CheckoutRemoved)
			})
		}
	}
}

// Git reports a file marked skip-worktree or assume-unchanged as clean, so
// neither its status nor "git worktree remove" protects the edit.
func TestRemovalProtectsOnlyRealChangesInMarkedFiles(t *testing.T) {
	t.Parallel()
	const marked = "marked file"
	mark := func(flag string) func(*testing.T, string) {
		return func(t *testing.T, path string) { git(t, path, "update-index", flag, marked) }
	}
	write := func(content string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(filepath.Join(path, marked), []byte(content), 0o600))
		}
	}
	edit := write("keep me\n")
	for _, test := range []struct {
		name           string
		mark, change   func(*testing.T, string)
		force, protect bool
		refused        bool
	}{
		{name: "skip-worktree edit", mark: mark("--skip-worktree"), change: edit, refused: true},
		{name: "assume-unchanged edit", mark: mark("--assume-unchanged"), change: edit, refused: true},
		{name: "core.ignoreStat edit", mark: func(t *testing.T, path string) {
			git(t, path, "config", "core.ignoreStat", "true")
			mark("--assume-unchanged")(t, path)
		}, change: edit, refused: true},
		{name: "rewritten with the same content", mark: mark("--skip-worktree"), change: write("original\n")},
		{name: "left out by sparse checkout", mark: func(t *testing.T, path string) {
			git(t, path, "sparse-checkout", "set", "--no-cone", "/other")
			require.NoFileExists(t, filepath.Join(path, marked))
		}},
		{name: "line endings with attributes left out by sparse checkout", mark: func(t *testing.T, path string) {
			git(t, path, "sparse-checkout", "set", "--no-cone", "/*", "!/.gitattributes")
			require.NoFileExists(t, filepath.Join(path, ".gitattributes"))
			git(t, path, "config", "core.autocrlf", "true")
			mark("--assume-unchanged")(t, path)
		}, change: write("original\r\n"), refused: true},
		{name: "force", mark: mark("--skip-worktree"), change: edit, force: true},
		{name: "force for reported changes only", mark: mark("--skip-worktree"), change: edit, force: true, protect: true, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			for _, name := range []string{marked, "other"} {
				require.NoError(t, os.WriteFile(filepath.Join(path, name), []byte("original\n"), 0o600))
			}
			require.NoError(t, os.WriteFile(filepath.Join(path, ".gitattributes"), []byte("* -text\n"), 0o600))
			git(t, path, "add", ".")
			git(t, path, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "files")
			test.mark(t, path)
			repo := open(t, root, kwtPolicy())

			_, err := repo.Remove(t.Context(), worktree.RemovalRequest{
				Path: path, DeferNativePreflight: true, Force: test.force, ProtectHiddenChanges: test.protect,
				Claim: func(_ context.Context, _ func() error, remove func() (worktree.RemovalResult, error)) (bool, error) {
					// Change it late: the last check before Git deletes must see it.
					if test.change != nil {
						test.change(t, path)
					}
					_, err := remove()
					return true, err
				},
			})

			if !test.refused {
				require.NoError(t, err)
				require.NoDirExists(t, path)
				return
			}
			var condition *worktree.ConditionError
			require.ErrorAs(t, err, &condition)
			require.Equal(t, worktree.ReasonHiddenChanges, condition.Reason)
			require.ErrorContains(t, err, marked)
			require.FileExists(t, filepath.Join(path, marked))
		})
	}
}

func TestRemovalReportsPartialEffectsWithoutDeletingBranches(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"checkout remnant", "branch failure"} {
		t.Run(variant, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			registration := git(t, path, "rev-parse", "--absolute-git-dir")
			expectedOID := git(t, path, "rev-parse", "HEAD")
			c, err := worktree.NewCoordinator(kwtPolicy())
			require.NoError(t, err)
			boundaryFailure := errors.New("fixture removal failure")
			repo, err := c.Open(t.Context(), worktree.RepositoryOptions{Path: root, Runner: testGitRunner(), RunGit: func(ctx context.Context, r gitcmd.Runner, dir string, args ...string) ([]byte, error) {
				if variant == "branch failure" && len(args) > 1 && args[0] == "branch" && (args[1] == "-d" || args[1] == "-D") {
					return nil, boundaryFailure
				}
				out, err := r.Output(ctx, dir, args...)
				if variant == "checkout remnant" && slices.Contains(args, "worktree") && slices.Contains(args, "remove") && err == nil {
					require.NoError(t, os.Mkdir(path, 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(path, "keep"), []byte("residue"), 0o600))
					return out, boundaryFailure
				}
				return out, err
			}})
			require.NoError(t, err)
			var duringClaim worktree.RemovalResult
			result, err := repo.Remove(t.Context(), worktree.RemovalRequest{Path: path, Authority: worktree.ExactRegisteredPath, DeleteObservedBranch: true,
				Claim: func(_ context.Context, _ func() error, remove func() (worktree.RemovalResult, error)) (bool, error) {
					var err error
					duringClaim, err = remove()
					require.True(t, duringClaim.RegistrationRemoved)
					require.Equal(t, variant == "branch failure", duringClaim.CheckoutRemoved)
					return true, err
				},
			})
			require.ErrorIs(t, err, boundaryFailure)
			require.True(t, result.RegistrationRemoved)
			require.NoDirExists(t, registration)
			require.Equal(t, variant == "branch failure", result.CheckoutRemoved)
			require.Empty(t, result.BranchesRemoved)
			require.Equal(t, expectedOID, git(t, root, "rev-parse", "refs/heads/topic"))
			if variant == "checkout remnant" {
				require.FileExists(t, filepath.Join(path, "keep"))
			}
		})
	}
}

func TestMaintenanceRepairsBeforePruningOnlyReviewedRecords(t *testing.T) {
	t.Parallel()
	for _, unexpected := range []bool{false, true} {
		t.Run(map[bool]string{true: "unexpected", false: "reviewed"}[unexpected], func(t *testing.T) {
			t.Parallel()
			root, live := fixture(t)
			missing := filepath.Join(t.TempDir(), "missing")
			git(t, root, "worktree", "add", "-b", "missing", missing)
			require.NoError(t, os.RemoveAll(missing))
			moved := filepath.Join(t.TempDir(), "moved")
			require.NoError(t, os.Rename(root, moved))
			repo := open(t, moved, kwtPolicy())
			before, err := repo.Inspect(t.Context())
			require.NoError(t, err)
			expected := make([]worktree.StructuralCondition, 0, len(before.Entries))
			for _, entry := range before.Entries {
				expected = append(expected, worktree.StructuralCondition{Path: entry.Path, GitDir: entry.GitDir, DotGitTarget: entry.DotGitTarget, Generation: entry.Generation, Exists: entry.Exists})
			}
			if unexpected {
				extra := filepath.Join(t.TempDir(), "extra")
				git(t, moved, "worktree", "add", "-b", "extra", extra)
				require.NoError(t, os.RemoveAll(extra))
			}
			after, err := repo.Maintain(t.Context(), worktree.MaintenanceRequest{Expected: expected, Repair: true, Prune: true})
			require.NoError(t, err)
			require.Equal(t, "topic", git(t, live, "branch", "--show-current"))
			require.NoDirExists(t, filepath.Join(moved, ".git", "worktrees", "missing"))
			if unexpected {
				require.Len(t, after.Entries, 3)
				require.DirExists(t, filepath.Join(moved, ".git", "worktrees", "extra"))
			} else {
				require.Len(t, after.Entries, 2)
			}
		})
	}
}

func TestMaintenanceRejectsActiveCreation(t *testing.T) {
	t.Parallel()
	root, _ := fixture(t)
	repo := open(t, root, kwtPolicy())
	lock := flock.New(filepath.Join(root, ".git", "kwt-worktree-create.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { require.NoError(t, lock.Unlock()) })
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "kwt-worktree-create.path"), []byte(filepath.Join(t.TempDir(), "creating")), 0o600))
	_, err := repo.Maintain(t.Context(), worktree.MaintenanceRequest{Prune: true})
	require.Error(t, err)
}

func TestRemovalReportsEffectsAfterCancellation(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c, err := worktree.NewCoordinator(kwtPolicy())
	require.NoError(t, err)
	repo, err := c.Open(ctx, worktree.RepositoryOptions{Path: root, Runner: testGitRunner(), RunGit: func(ctx context.Context, r gitcmd.Runner, dir string, args ...string) ([]byte, error) {
		out, err := r.Output(ctx, dir, args...)
		if slices.Contains(args, "worktree") && slices.Contains(args, "remove") && err == nil {
			cancel()
			return out, ctx.Err()
		}
		return out, err
	}})
	require.NoError(t, err)
	result, err := repo.Remove(ctx, worktree.RemovalRequest{Path: path, Authority: worktree.ExactRegisteredPath, DeleteObservedBranch: true})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, result.CheckoutRemoved)
	require.True(t, result.RegistrationRemoved)
	require.Equal(t, []string{"topic"}, result.BranchesRemaining)
	require.NotEmpty(t, git(t, root, "rev-parse", "refs/heads/topic"))
}

func TestRemovalOfMissingCheckoutKeepsOtherRegistrations(t *testing.T) {
	t.Parallel()
	root, repo, req := removalFixture(t)
	other := filepath.Join(t.TempDir(), "other")
	git(t, root, "worktree", "add", "-b", "other", other)
	otherRegistration := git(t, other, "rev-parse", "--absolute-git-dir")
	require.NoError(t, os.RemoveAll(req.Path))
	require.NoError(t, os.RemoveAll(other))
	req.Conditions = nil
	result, err := repo.Remove(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.CheckoutRemoved)
	require.True(t, result.RegistrationRemoved)
	require.DirExists(t, otherRegistration)
}

func TestExactRemovalRejectsForeignReplacementAndSubdirectory(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	repo := open(t, root, kwtPolicy())
	subdir := filepath.Join(path, "subdir")
	require.NoError(t, os.Mkdir(subdir, 0o700))
	_, err := repo.Remove(t.Context(), worktree.RemovalRequest{Path: subdir, Force: true})
	require.Error(t, err)
	require.DirExists(t, subdir)
	other, _ := fixture(t)
	require.NoError(t, os.RemoveAll(path))
	git(t, other, "worktree", "add", "-b", "replacement", path)
	_, err = repo.Remove(t.Context(), worktree.RemovalRequest{Path: path, Force: true})
	require.ErrorIs(t, err, worktree.ErrWorktreeRepositoryMismatch)
	require.Equal(t, "replacement", git(t, path, "branch", "--show-current"))
}

func TestRemoveMissingArtifactsStillDeletesRequestedBranches(t *testing.T) {
	t.Parallel()
	for _, expected := range []string{"current", "moved"} {
		t.Run(expected, func(t *testing.T) {
			t.Parallel()
			root, _ := fixture(t)
			git(t, root, "branch", "leftover")
			oid := git(t, root, "rev-parse", "leftover")
			if expected == "moved" {
				git(t, root, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "--allow-empty", "-m", "advance")
				git(t, root, "branch", "-f", "leftover", "HEAD")
			}
			repo := open(t, root, kwtPolicy())
			result, err := repo.Remove(t.Context(), worktree.RemovalRequest{
				Path:     filepath.Join(t.TempDir(), "gone"),
				Branches: []managed.BranchRemoval{{Name: "leftover", ExpectedOID: oid, Force: true}},
			})
			require.True(t, result.CheckoutRemoved)
			require.True(t, result.RegistrationRemoved)
			if expected == "current" {
				require.NoError(t, err)
				require.Equal(t, []string{"leftover"}, result.BranchesRemoved)
				require.Empty(t, result.BranchesRemaining)
				require.Empty(t, result.Remaining.Branch)
				_, err = testGitRunner().Output(t.Context(), root, "rev-parse", "--verify", "refs/heads/leftover")
				require.Error(t, err)
				return
			}
			require.Error(t, err)
			require.Equal(t, []string{"leftover"}, result.BranchesRemaining)
			require.Equal(t, "leftover", result.Remaining.Branch)
			require.NotEmpty(t, git(t, root, "rev-parse", "refs/heads/leftover"))
		})
	}
}

// Git cannot remove the directory it runs in on Windows, and it cannot delete a
// branch from a working directory that removal just deleted. Removal must run
// outside the target even when the repository was opened from that checkout.
func TestRemoveRunsOutsideTheCheckoutItOpenedFrom(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	head := git(t, root, "rev-parse", "refs/heads/topic")
	repo := open(t, path, kwtPolicy())

	result, err := repo.Remove(t.Context(), worktree.RemovalRequest{
		Path:     path,
		Branches: []managed.BranchRemoval{{Name: "topic", ExpectedOID: head, Force: true}},
	})

	require.NoError(t, err)
	require.True(t, result.CheckoutRemoved)
	require.Equal(t, []string{"topic"}, result.BranchesRemoved)
	require.NoDirExists(t, path)
	_, err = testGitRunner().Output(t.Context(), root, "rev-parse", "--verify", "refs/heads/topic")
	require.Error(t, err)
}

// stopRebase leaves a rebase waiting in a checkout without changed files.
func stopRebase(t *testing.T, path string) {
	t.Helper()
	git(t, path, "-c", "sequence.editor=echo break >>", "rebase", "-i", "HEAD")
	require.Empty(t, git(t, path, "status", "--porcelain"))
}

// Neither Git's status nor "git worktree remove" protects a stopped rebase.
func TestRemovalKeepsOperationInProgress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		req     worktree.RemovalRequest
		removed bool
	}{
		{name: "plain"},
		{name: "Git checks the files", req: worktree.RemovalRequest{DeferNativePreflight: true}},
		{name: "only file changes accepted", req: worktree.RemovalRequest{Force: true, DeferNativePreflight: true, Conditions: &worktree.RemovalConditions{RequireNoOperation: true}}},
		{name: "force", req: worktree.RemovalRequest{Force: true, DeferNativePreflight: true}, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			stopRebase(t, path)
			tc.req.Path = path

			result, err := open(t, root, kwtPolicy()).Remove(t.Context(), tc.req)

			require.Equal(t, tc.removed, result.CheckoutRemoved)
			if tc.removed {
				require.NoError(t, err)
				return
			}
			var condition *worktree.ConditionError
			require.ErrorAs(t, err, &condition)
			require.Equal(t, worktree.ReasonOperationInProgress, condition.Reason)
			git(t, path, "rebase", "--continue")
		})
	}
}

// A fenced removal whose worktree disappeared before inspection names a
// generation that no longer exists; callers treat that as a refreshable
// conflict, not an internal failure.
func TestFencedRemovalOfVanishedWorktreeReportsGenerationChange(t *testing.T) {
	t.Parallel()
	for _, fence := range []string{"identity", "generation"} {
		t.Run(fence, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			repo := open(t, root, kwtPolicy())
			identity := worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true}
			generation, err := repo.EnsureIdentity(t.Context(), path, identity)
			require.NoError(t, err)
			git(t, root, "worktree", "remove", "--force", path)
			req := worktree.RemovalRequest{Path: path}
			if fence == "identity" {
				req.Authority = worktree.MatchingIdentity
				req.Identity = worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation}
			} else {
				req.Conditions = &worktree.RemovalConditions{Generation: generation}
			}

			_, err = repo.Remove(t.Context(), req)

			var condition *worktree.ConditionError
			require.ErrorAs(t, err, &condition)
			require.Equal(t, worktree.ReasonGenerationChanged, condition.Reason)
		})
	}
}

func TestRemovalLockedWorktreeReportsReasonAndRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason, basename string
		force                  bool
	}{
		{name: "without reason", basename: "locked"},
		{name: "with reason", reason: `{"build":"1785775286","owner":"supacode","version":"0.10.8"}`, basename: "locked", force: true},
		{name: "quoted path", reason: "external owner", basename: "owner's ‘left’ ‚low‛ $(echo injected) worktree", force: true},
		{name: "literal backticks", reason: "`maintenance`", basename: "locked"},
		{name: "literal single quotes", reason: "'x'", basename: "locked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, original := fixture(t)
			path := filepath.Join(filepath.Dir(original), tc.basename)
			git(t, root, "worktree", "move", original, path)
			git(t, root, "worktree", "lock", "--reason", tc.reason, path)
			repo := open(t, root, kwtPolicy())
			before := git(t, root, "worktree", "list", "--porcelain")
			req := worktree.RemovalRequest{Path: path, Force: tc.force}

			_, err := repo.InspectRemoval(t.Context(), req)
			require.Error(t, err)
			result, removeErr := repo.Remove(t.Context(), req)
			require.EqualError(t, removeErr, err.Error())
			var condition *worktree.ConditionError
			require.ErrorAs(t, removeErr, &condition)
			require.Equal(t, worktree.ReasonLocked, condition.Reason)
			require.Equal(t, path, condition.Path)
			require.False(t, result.CheckoutRemoved)
			require.False(t, result.RegistrationRemoved)
			require.DirExists(t, path)
			require.Equal(t, before, git(t, root, "worktree", "list", "--porcelain"))
			require.Contains(t, removeErr.Error(), "locked by Git")
			if tc.reason == "" {
				require.Contains(t, removeErr.Error(), "No lock reason was recorded.")
			} else {
				require.Contains(t, removeErr.Error(), "Git reported: "+tc.reason)
			}
			_, hint, ok := strings.Cut(removeErr.Error(), "Run ")
			require.True(t, ok)
			command, _, ok := strings.Cut(hint, " from its repository")
			require.True(t, ok)
			require.Contains(t, command, "git worktree unlock ")
			require.Contains(t, hint, "then retry deletion")
			// Exercise the exact recovery command, not a reconstructed argv.
			shell, args := "sh", []string{"-c", command}
			if runtime.GOOS == "windows" {
				shell, args = "powershell.exe", []string{"-NoProfile", "-Command", command}
			}
			cmd := exec.CommandContext(t.Context(), shell, args...)
			cmd.Dir = root
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
			result, err = repo.Remove(t.Context(), req)
			require.NoError(t, err)
			require.True(t, result.CheckoutRemoved)
		})
	}
}

// nestWorktree adds a worktree that Git ignores from the outside and that holds
// uncommitted work, then returns the uncommitted file.
func nestWorktree(t *testing.T, root, path string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte(filepath.Base(path)+"/\n"), 0o600))
	git(t, root, "worktree", "add", "--detach", path)
	work := filepath.Join(path, "uncommitted.txt")
	require.NoError(t, os.WriteFile(work, []byte("keep"), 0o600))
	return work
}

func TestRemovalRefusesToDeleteNestedWorktree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(*worktree.RemovalRequest)
	}{
		{name: "default", set: func(*worktree.RemovalRequest) {}},
		{name: "deferred preflight", set: func(req *worktree.RemovalRequest) { req.DeferNativePreflight = true }},
		{name: "force", set: func(req *worktree.RemovalRequest) { req.Force = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			nested := filepath.Join(path, "agents", "nested")
			work := nestWorktree(t, root, nested)
			repo := open(t, root, kwtPolicy())
			before := git(t, root, "worktree", "list", "--porcelain")
			req := worktree.RemovalRequest{Path: path, Claim: func(context.Context, func() error, func() (worktree.RemovalResult, error)) (bool, error) {
				t.Error("a refused removal must not reach the caller's claim")
				return false, nil
			}}
			tc.set(&req)

			_, err := repo.InspectRemoval(t.Context(), req)
			requireNestedRefusal(t, err, path, "'"+filepath.Join("agents", "nested")+"'")
			_, err = repo.Remove(t.Context(), req)
			requireNestedRefusal(t, err, path, "'"+filepath.Join("agents", "nested")+"'")
			require.FileExists(t, work)
			require.Equal(t, before, git(t, root, "worktree", "list", "--porcelain"))

			_, err = repo.Remove(t.Context(), worktree.RemovalRequest{Path: nested, Force: true})
			require.NoError(t, err)
			req.Claim = nil
			result, err := repo.Remove(t.Context(), req)
			require.NoError(t, err)
			require.True(t, result.CheckoutRemoved)
		})
	}
}

func TestRemovalDeletesOnlyTheNestedWorktreesThatWereNamed(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	named, other := filepath.Join(path, "agents", "named"), filepath.Join(path, "agents", "other")
	nestWorktree(t, root, named)
	work := nestWorktree(t, root, other)
	git(t, root, "worktree", "lock", named)
	repo := open(t, root, kwtPolicy())
	agreed := agreeToLose(t, repo, named)

	req := worktree.RemovalRequest{Path: path, Force: true, Nested: []worktree.NestedWorktree{agreed}}
	_, err := repo.Remove(t.Context(), req)
	requireNestedRefusal(t, err, path, "'"+filepath.Join("agents", "other")+"'")
	require.NotContains(t, err.Error(), "named")
	require.FileExists(t, work)

	// Naming a folder that contains a worktree does not name the worktree.
	req.Nested = []worktree.NestedWorktree{{Path: filepath.Join(path, "agents"), Identity: agreed.Identity}}
	_, err = repo.Remove(t.Context(), req)
	requireNestedRefusal(t, err, path, "'"+filepath.Join("agents", "named")+"'")

	req.Nested = []worktree.NestedWorktree{agreed, agreeToLose(t, repo, other)}
	result, err := repo.Remove(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.CheckoutRemoved)
	require.NoDirExists(t, path)
}

// agreeToLose does what an app does when it asks the user about a nested worktree.
func agreeToLose(t *testing.T, repo *worktree.Repository, path string) worktree.NestedWorktree {
	t.Helper()
	identity := worktree.IdentityPolicy{FileName: "app-identity", Generate: true}
	value, err := repo.EnsureIdentity(t.Context(), path, identity)
	require.NoError(t, err)
	return worktree.NestedWorktree{Path: path, Identity: worktree.IdentityPolicy{FileName: identity.FileName, Value: value}}
}

func TestRemovalKeepsWhatReplacedANamedNestedWorktree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// replace runs after the first check and returns a file that must survive.
		replace func(t *testing.T, root, named string) string
	}{
		{name: "another worktree", replace: func(t *testing.T, root, named string) string {
			git(t, root, "worktree", "remove", "--force", named)
			return nestWorktree(t, root, named)
		}},
		{name: "another repository", replace: func(t *testing.T, _, named string) string {
			require.NoError(t, os.Rename(named, filepath.Join(resolvedTempDir(t), "moved")))
			git(t, filepath.Dir(named), "init", named)
			work := filepath.Join(named, "uncommitted.txt")
			require.NoError(t, os.WriteFile(work, []byte("keep"), 0o600))
			return work
		}},
		{name: "another repository after git worktree move", replace: func(t *testing.T, root, named string) string {
			git(t, root, "worktree", "move", named, filepath.Join(resolvedTempDir(t), "moved"))
			git(t, filepath.Dir(named), "init", named)
			work := filepath.Join(named, "uncommitted.txt")
			require.NoError(t, os.WriteFile(work, []byte("keep"), 0o600))
			return work
		}},
		{name: "a renamed worktree", replace: func(t *testing.T, root, named string) string {
			other := filepath.Join(resolvedTempDir(t), "other")
			nestWorktree(t, root, other)
			require.NoError(t, os.Rename(named, filepath.Join(resolvedTempDir(t), "moved")))
			require.NoError(t, os.Rename(other, named))
			return filepath.Join(named, "uncommitted.txt")
		}},
		{name: "a symlink to another worktree inside", replace: func(t *testing.T, root, named string) string {
			git(t, root, "worktree", "remove", "--force", named)
			other := filepath.Join(filepath.Dir(named), "other")
			work := nestWorktree(t, root, other)
			symlink(t, other, named)
			return work
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			named := filepath.Join(path, "agents", "named")
			nestWorktree(t, root, named)
			repo := open(t, root, kwtPolicy())
			req := worktree.RemovalRequest{Path: path, Force: true, Nested: []worktree.NestedWorktree{agreeToLose(t, repo, named)}}
			var work string
			req.Claim = func(_ context.Context, check func() error, remove func() (worktree.RemovalResult, error)) (bool, error) {
				if err := check(); err != nil {
					return false, err
				}
				work = tc.replace(t, root, named)
				_, err := remove()
				return true, err
			}
			_, err := repo.Remove(t.Context(), req)
			var condition *worktree.ConditionError
			require.ErrorAs(t, err, &condition)
			require.Equal(t, worktree.ReasonNestedWorktree, condition.Reason)
			require.FileExists(t, work)
		})
	}
}

func requireNestedRefusal(t *testing.T, err error, path, shown string) {
	t.Helper()
	var condition *worktree.ConditionError
	require.ErrorAs(t, err, &condition)
	require.Equal(t, worktree.ReasonNestedWorktree, condition.Reason)
	require.Equal(t, path, condition.Path)
	require.Contains(t, condition.Error(), shown)
}

func TestRemovalFindsNestedWorktreeThroughPathAliases(t *testing.T) {
	t.Parallel()
	recordThrough := func(t *testing.T, outer, nested string) {
		recorded := filepath.Join(outer, "sub", "agents", "nested")
		gitDir := git(t, nested, "rev-parse", "--absolute-git-dir")
		require.NoError(t, os.WriteFile(filepath.Join(gitDir, "gitdir"), []byte(filepath.ToSlash(recorded)+"/.git\n"), 0o600))
	}
	for _, tc := range []struct {
		name string
		// arrange returns the path to remove.
		arrange func(t *testing.T, path, nested string) string
	}{
		{name: "removal requested through a symlinked parent", arrange: func(t *testing.T, path, nested string) string {
			alias := filepath.Join(resolvedTempDir(t), "alias")
			symlink(t, filepath.Dir(path), alias)
			return filepath.Join(alias, filepath.Base(path))
		}},
		{name: "nested registration records a symlinked parent", arrange: func(t *testing.T, path, nested string) string {
			alias := filepath.Join(resolvedTempDir(t), "alias")
			symlink(t, filepath.Dir(path), alias)
			recordThrough(t, filepath.Join(alias, filepath.Base(path)), nested)
			return path
		}},
		{name: "symlinked parent and an unreadable folder on the way", arrange: func(t *testing.T, path, nested string) string {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("needs a folder that its permissions close")
			}
			alias := filepath.Join(resolvedTempDir(t), "alias")
			symlink(t, filepath.Dir(path), alias)
			recordThrough(t, filepath.Join(alias, filepath.Base(path)), nested)
			sub := filepath.Join(path, "sub")
			require.NoError(t, os.Chmod(sub, 0))
			t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
			return path
		}},
		{name: "different letter case", arrange: func(t *testing.T, path, nested string) string {
			upper := filepath.Join(filepath.Dir(path), strings.ToUpper(filepath.Base(path)))
			if _, err := os.Stat(upper); err != nil {
				t.Skip("filesystem distinguishes letter case")
			}
			recordThrough(t, upper, nested)
			return path
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			nested := filepath.Join(path, "sub", "agents", "nested")
			nestWorktree(t, root, nested)
			target := tc.arrange(t, path, nested)

			_, err := open(t, root, kwtPolicy()).Remove(t.Context(), worktree.RemovalRequest{
				Path: target, Force: true,
				Claim: func(context.Context, func() error, func() (worktree.RemovalResult, error)) (bool, error) {
					t.Error("a refused removal must not reach the caller's claim")
					return false, nil
				},
			})

			requireNestedRefusal(t, err, target, "nested'")
		})
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestRemovalIgnoresWorktreesItWouldNotDelete(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, root, path string)
	}{
		{name: "sibling sharing a name prefix", arrange: func(t *testing.T, root, path string) {
			nestWorktree(t, root, path+"-2")
		}},
		{name: "worktree inside a sibling that differs only by case", arrange: func(t *testing.T, root, path string) {
			sibling := filepath.Join(filepath.Dir(path), strings.ToUpper(filepath.Base(path)))
			if _, err := os.Stat(sibling); err == nil {
				t.Skip("filesystem ignores letter case")
			}
			nestWorktree(t, root, filepath.Join(sibling, "nested"))
		}},
		{name: "registration whose folder is gone", arrange: func(t *testing.T, root, path string) {
			nested := filepath.Join(path, "nested")
			nestWorktree(t, root, nested)
			require.NoError(t, os.RemoveAll(nested))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, path := fixture(t)
			tc.arrange(t, root, path)

			result, err := open(t, root, kwtPolicy()).Remove(t.Context(), worktree.RemovalRequest{Path: path})

			require.NoError(t, err)
			require.True(t, result.CheckoutRemoved)
		})
	}
}

// The checkout probes taken before the repository lock can be older than the
// removal, so a nested folder restored in between must still be found.
func TestRemovalFindsNestedFolderRestoredInsideClaim(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	nested := filepath.Join(path, "nested")
	work := nestWorktree(t, root, nested)
	away := filepath.Join(resolvedTempDir(t), "away")
	require.NoError(t, os.Rename(nested, away))

	_, err := open(t, root, kwtPolicy()).Remove(t.Context(), worktree.RemovalRequest{
		Path: path,
		Claim: func(_ context.Context, _ func() error, remove func() (worktree.RemovalResult, error)) (bool, error) {
			require.NoError(t, os.Rename(away, nested))
			_, err := remove()
			return true, err
		},
	})

	requireNestedRefusal(t, err, path, "'nested'")
	require.FileExists(t, work)
}

// The record of a replaced checkout is the only thing that lets removal find it.
func TestRemovalKeepsNestedCheckoutOfAnotherRepository(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	other, _ := fixture(t)
	nested := filepath.Join(path, "nested")
	nestWorktree(t, root, nested)
	require.NoError(t, os.RemoveAll(nested))
	work := nestWorktree(t, other, nested)

	_, err := open(t, root, kwtPolicy()).Remove(t.Context(), worktree.RemovalRequest{Path: path, Force: true})

	requireNestedRefusal(t, err, path, "'nested'")
	require.FileExists(t, work)
}

func TestRemovalRefusesNonEmptyUninitializedSubmodule(t *testing.T) {
	t.Parallel()
	for _, deferPreflight := range []bool{true, false} {
		t.Run(fmt.Sprintf("defer=%t", deferPreflight), func(t *testing.T) {
			t.Parallel()
			sub := resolvedTempDir(t)
			git(t, sub, "init", "-b", "main")
			require.NoError(t, os.WriteFile(filepath.Join(sub, "sub.txt"), []byte("sub\n"), 0o600))
			git(t, sub, "add", "sub.txt")
			git(t, sub, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "sub")

			root := resolvedTempDir(t)
			git(t, root, "init", "-b", "main")
			git(t, root, "-c", "protocol.file.allow=always", "submodule", "add", sub, "deps/sub")
			git(t, root, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "add submodule")

			path := filepath.Join(resolvedTempDir(t), "topic")
			git(t, root, "worktree", "add", "-b", "topic", path)

			repo := open(t, root, kwtPolicy())
			generation, err := repo.EnsureIdentity(t.Context(), path, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
			require.NoError(t, err)

			// Place a local file inside the uninitialized submodule directory.
			untracked := filepath.Join(path, "deps", "sub", "local-notes.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(untracked), 0o700))
			require.NoError(t, os.WriteFile(untracked, []byte("keep\n"), 0o600))

			req := worktree.RemovalRequest{
				Path:                 path,
				Authority:            worktree.MatchingIdentity,
				Identity:             worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation},
				DeferNativePreflight: deferPreflight,
			}
			result, err := repo.Remove(t.Context(), req)
			var condition *worktree.ConditionError
			require.ErrorAs(t, err, &condition)
			require.Equal(t, worktree.ReasonHiddenChanges, condition.Reason)
			require.Contains(t, condition.Error(), "uninitialized submodule")
			require.False(t, result.CheckoutRemoved)
			require.FileExists(t, untracked)

			// Mixed visible edits + uninitialized submodule file: a retry that
			// discards visible edits while protecting hidden files must still
			// refuse and preserve the submodule file.
			visibleEdit := filepath.Join(path, "visible-edit.txt")
			require.NoError(t, os.WriteFile(visibleEdit, []byte("dirty\n"), 0o600))
			retryReq := req
			retryReq.Force = true
			retryReq.ProtectHiddenChanges = true
			result, err = repo.Remove(t.Context(), retryReq)
			require.ErrorAs(t, err, &condition)
			require.Equal(t, worktree.ReasonHiddenChanges, condition.Reason)
			require.False(t, result.CheckoutRemoved)
			require.FileExists(t, untracked)
			require.NoError(t, os.Remove(visibleEdit))

			if deferPreflight {
				// Once the uninitialized submodule directory is empty, normal removal succeeds.
				require.NoError(t, os.Remove(untracked))
				result, err = repo.Remove(t.Context(), req)
			} else {
				// Explicit Force without ProtectHiddenChanges (CLI --force) bypasses the check.
				forceReq := req
				forceReq.Force = true
				forceReq.ProtectHiddenChanges = false
				result, err = repo.Remove(t.Context(), forceReq)
			}
			require.NoError(t, err)
			require.True(t, result.CheckoutRemoved)
			require.NoDirExists(t, path)
		})
	}
}

func TestRemovalRefusesCaseVariantUntrackedFileUnderIgnoreCase(t *testing.T) {
	t.Parallel()
	root, path := fixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(path, "f"), []byte("tracked\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(path, "README.TXT"), []byte("tracked readme\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(path, "IGNORED.LOG"), []byte("tracked log\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(path, ".gitignore"), []byte("build/\n*.txt\n!readme.txt\nignored.log\n"), 0o600))
	git(t, path, "add", "-f", "f", "README.TXT", "IGNORED.LOG", ".gitignore")
	git(t, path, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "track case-sensitive fixtures")
	git(t, root, "config", "core.ignorecase", "true")

	// Check whether this filesystem distinguishes letter case.
	variant := filepath.Join(path, "F")
	if _, err := os.Lstat(variant); err == nil {
		t.Skip("filesystem ignores letter case")
	}
	require.NoError(t, os.WriteFile(variant, []byte("keep\n"), 0o600))

	repo := open(t, root, kwtPolicy())
	generation, err := repo.EnsureIdentity(t.Context(), path, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	req := worktree.RemovalRequest{
		Path:                 path,
		Authority:            worktree.MatchingIdentity,
		Identity:             worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation},
		DeferNativePreflight: true,
	}
	result, err := repo.Remove(t.Context(), req)
	var condition *worktree.ConditionError
	require.ErrorAs(t, err, &condition)
	require.Equal(t, worktree.ReasonHiddenChanges, condition.Reason)
	require.Contains(t, condition.Error(), "letter case")
	require.False(t, result.CheckoutRemoved)
	require.FileExists(t, variant)

	// Mixed visible edits + case-variant untracked file: a retry that discards
	// visible edits while protecting hidden files must still refuse and preserve
	// the case-variant file.
	visibleEdit := filepath.Join(path, "visible-edit.go")
	require.NoError(t, os.WriteFile(visibleEdit, []byte("dirty\n"), 0o600))
	retryReq := req
	retryReq.Force = true
	retryReq.ProtectHiddenChanges = true
	result, err = repo.Remove(t.Context(), retryReq)
	require.ErrorAs(t, err, &condition)
	require.Equal(t, worktree.ReasonHiddenChanges, condition.Reason)
	require.False(t, result.CheckoutRemoved)
	require.FileExists(t, variant)
	require.NoError(t, os.Remove(visibleEdit))
	require.NoError(t, os.Remove(variant))

	// Case-dependent .gitignore negation (!readme.txt under core.ignorecase=true)
	// keeps Readme.txt untracked rather than ignored, so removal must still refuse
	// even when IncludeIgnored is false.
	negatedVariant := filepath.Join(path, "Readme.txt")
	require.NoError(t, os.WriteFile(negatedVariant, []byte("keep readme\n"), 0o600))
	result, err = repo.Remove(t.Context(), req)
	require.ErrorAs(t, err, &condition)
	require.Equal(t, worktree.ReasonHiddenChanges, condition.Reason)
	require.False(t, result.CheckoutRemoved)
	require.FileExists(t, negatedVariant)
	require.NoError(t, os.Remove(negatedVariant))

	// Genuinely ignored files — both a case-variant matching ignored.log and an
	// ignored Build/ folder with no tracked match — must still allow normal
	// removal when IncludeIgnored is false.
	require.NoError(t, os.WriteFile(filepath.Join(path, "Ignored.log"), []byte("ign"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(path, "Build"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "Build", "artifact.o"), []byte("obj"), 0o600))

	result, err = repo.Remove(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.CheckoutRemoved)
	require.NoDirExists(t, path)
}

func TestRemovalRefusesSymlinkInParentPath(t *testing.T) {
	t.Parallel()
	base := resolvedTempDir(t)
	root := filepath.Join(base, "repo")
	require.NoError(t, os.CopyFS(root, os.DirFS(ensureFixtureTemplate(t))))

	parent := filepath.Join(base, "parent")
	require.NoError(t, os.MkdirAll(parent, 0o700))
	wtPath := filepath.Join(parent, "topic")
	git(t, root, "worktree", "add", "-b", "topic", wtPath)
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "keep.txt"), []byte("keep\n"), 0o600))

	repo := open(t, root, kwtPolicy())
	generation, err := repo.EnsureIdentity(t.Context(), wtPath, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	// Move the parent directory elsewhere and link it back with a symlink.
	relocated := filepath.Join(base, "relocated")
	require.NoError(t, os.Rename(parent, relocated))
	symlink(t, relocated, parent)
	relocatedWT := filepath.Join(relocated, "topic")
	keepFile := filepath.Join(relocatedWT, "keep.txt")
	require.FileExists(t, keepFile)

	// Both the registered path through the symlinked parent and the relocated
	// canonical path must be refused under MatchingIdentity, even with Force.
	for _, target := range []string{wtPath, relocatedWT} {
		result, err := repo.Remove(t.Context(), worktree.RemovalRequest{
			Path:                 target,
			Authority:            worktree.MatchingIdentity,
			Identity:             worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation},
			DeferNativePreflight: true,
			Force:                true,
		})
		require.Error(t, err)
		require.ErrorContains(t, err, "symlink")
		require.False(t, result.CheckoutRemoved)
		require.False(t, result.RegistrationRemoved)
		require.FileExists(t, keepFile)
	}

	// ExactRegisteredPath preserves the symlink target without deleting anything.
	result, err := repo.Remove(t.Context(), worktree.RemovalRequest{
		Path:      wtPath,
		Authority: worktree.ExactRegisteredPath,
		Force:     true,
	})
	require.NoError(t, err)
	require.Equal(t, worktree.PreserveSymlinkTarget, result.Disposition)
	require.False(t, result.CheckoutRemoved)
	require.False(t, result.RegistrationRemoved)
	require.FileExists(t, keepFile)
}

func TestRemovalRefusesRelativePathsWorktreeWithSymlinkedParent(t *testing.T) {
	t.Parallel()
	base := resolvedTempDir(t)
	root := filepath.Join(base, "repo")
	require.NoError(t, os.CopyFS(root, os.DirFS(ensureFixtureTemplate(t))))

	parent := filepath.Join(base, "parent")
	require.NoError(t, os.MkdirAll(parent, 0o700))
	wtPath := filepath.Join(parent, "topic")
	if out, err := testGitRunner().Output(t.Context(), root, "worktree", "add", "--relative-paths", "-b", "topic", wtPath); err != nil {
		if strings.Contains(string(out), "unknown option") || strings.Contains(err.Error(), "unknown option") {
			t.Skip("git does not support worktree --relative-paths")
		}
		require.NoError(t, err)
	}
	require.NoError(t, os.WriteFile(filepath.Join(wtPath, "keep.txt"), []byte("keep\n"), 0o600))

	repo := open(t, root, kwtPolicy())
	generation, err := repo.EnsureIdentity(t.Context(), wtPath, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	// Move the parent directory elsewhere and link it back with a symlink.
	relocated := filepath.Join(base, "relocated")
	require.NoError(t, os.Rename(parent, relocated))
	symlink(t, relocated, parent)
	relocatedWT := filepath.Join(relocated, "topic")
	keepFile := filepath.Join(relocatedWT, "keep.txt")
	require.FileExists(t, keepFile)

	for _, target := range []string{wtPath, relocatedWT} {
		result, err := repo.Remove(t.Context(), worktree.RemovalRequest{
			Path:                 target,
			Authority:            worktree.MatchingIdentity,
			Identity:             worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation},
			DeferNativePreflight: true,
			Force:                true,
		})
		require.Error(t, err)
		require.ErrorContains(t, err, "symlink")
		require.False(t, result.CheckoutRemoved)
		require.False(t, result.RegistrationRemoved)
		require.FileExists(t, keepFile)
	}

	result, err := repo.Remove(t.Context(), worktree.RemovalRequest{
		Path:      relocatedWT,
		Authority: worktree.ExactRegisteredPath,
		Force:     true,
	})
	require.NoError(t, err)
	require.Equal(t, worktree.PreserveSymlinkTarget, result.Disposition)
	require.False(t, result.CheckoutRemoved)
	require.False(t, result.RegistrationRemoved)
	require.FileExists(t, keepFile)
}

func TestRemovalHandlesColonPrefixedCaseVariantFilesUnderIgnoreCase(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows filenames cannot contain colons")
	}
	root, path := fixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(path, ":(TOP)IGNORED.LOG"), []byte("tracked\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(path, ":IGNORED.LOG"), []byte("tracked ignored\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(path, ".gitignore"), []byte("ignored.log\n:ignored.log\n"), 0o600))
	git(t, path, "add", "-f", "--", "./:(TOP)IGNORED.LOG", "./:IGNORED.LOG", ".gitignore")
	git(t, path, "-c", "user.name=Example", "-c", "user.email=example@example.com", "commit", "-m", "track colon-prefixed fixtures")
	git(t, root, "config", "core.ignorecase", "true")

	untracked := filepath.Join(path, ":(top)ignored.log")
	if _, err := os.Lstat(untracked); err == nil {
		t.Skip("filesystem ignores letter case")
	}
	require.NoError(t, os.WriteFile(untracked, []byte("keep\n"), 0o600))

	repo := open(t, root, kwtPolicy())
	generation, err := repo.EnsureIdentity(t.Context(), path, worktree.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)

	req := worktree.RemovalRequest{
		Path:                 path,
		Authority:            worktree.MatchingIdentity,
		Identity:             worktree.IdentityPolicy{FileName: "kwt-generation", Value: generation},
		DeferNativePreflight: true,
	}
	// Without a ./ prefix, Git reads :(top)ignored.log as pathspec magic for
	// ignored.log (which is ignored) and lets removal delete the untracked file.
	result, err := repo.Remove(t.Context(), req)
	var condition *worktree.ConditionError
	require.ErrorAs(t, err, &condition)
	require.Equal(t, worktree.ReasonHiddenChanges, condition.Reason)
	require.False(t, result.CheckoutRemoved)
	require.FileExists(t, untracked)
	require.NoError(t, os.Remove(untracked))

	// Without a ./ prefix, Git rejects :Ignored.log as invalid pathspec magic
	// and falsely refuses to remove a worktree with only an ignored file.
	require.NoError(t, os.WriteFile(filepath.Join(path, ":Ignored.log"), []byte("ign\n"), 0o600))
	result, err = repo.Remove(t.Context(), req)
	require.NoError(t, err)
	require.True(t, result.CheckoutRemoved)
	require.NoDirExists(t, path)
}
