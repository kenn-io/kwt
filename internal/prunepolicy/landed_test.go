package prunepolicy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initLandedRepo(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(dir, "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	runGit(t, repo, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o644))
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "initial")
	return repo
}

func TestEvaluateLandedCoversMergeSquashRebaseAndNewBranches(t *testing.T) {
	repo := initLandedRepo(t)
	g := git.NewForInventory(t.Context(), repo, nil)

	// 1. Brand-new branch at main with zero commits MUST NOT be landed.
	runGit(t, repo, "branch", "brand-new", "main")
	mainSHA := runGit(t, repo, "rev-parse", "main")
	res, err := EvaluateLanded(t.Context(), g, "brand-new", mainSHA, "main", mainSHA)
	require.NoError(t, err)
	assert.False(t, res.Landed)
	assert.Equal(t, NoUniqueCommits, res.Reason)

	// 2. Branch with kwt start commit and zero commits after main moves forward MUST NOT be landed.
	runGit(t, repo, "branch", "stale-unused", "main")
	runGit(t, repo, "config", "--local", git.StartCommitKey("stale-unused"), mainSHA)
	require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base2\n"), 0o644))
	runGit(t, repo, "add", "base.txt")
	runGit(t, repo, "commit", "-m", "main advances")
	newMainSHA := runGit(t, repo, "rev-parse", "main")

	res, err = EvaluateLanded(t.Context(), g, "stale-unused", mainSHA, "main", newMainSHA)
	require.NoError(t, err)
	assert.False(t, res.Landed)
	assert.Equal(t, NoUniqueCommits, res.Reason)

	// 3. Branch created outside kwt at an older commit of main with no commits MUST NOT be landed.
	runGit(t, repo, "branch", "unworked-old", mainSHA)
	res, err = EvaluateLanded(t.Context(), g, "unworked-old", mainSHA, "main", newMainSHA)
	require.NoError(t, err)
	assert.False(t, res.Landed)
	assert.Equal(t, NoUniqueCommits, res.Reason)

	// 4. Merge commit (--no-ff) IS landed.
	runGit(t, repo, "checkout", "-b", "merged-noff")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "noff.txt"), []byte("noff\n"), 0o644))
	runGit(t, repo, "add", "noff.txt")
	runGit(t, repo, "commit", "-m", "add noff")
	noffSHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "checkout", "main")
	runGit(t, repo, "merge", "--no-ff", "merged-noff", "-m", "Merge merged-noff")
	mainAfterMerge := runGit(t, repo, "rev-parse", "main")

	res, err = EvaluateLanded(t.Context(), g, "merged-noff", noffSHA, "main", mainAfterMerge)
	require.NoError(t, err)
	assert.True(t, res.Landed)
	assert.Equal(t, LandedByMergeCommit, res.Method)

	// 5. Squash merge (even after main moves further) IS landed.
	runGit(t, repo, "checkout", "-b", "squashed")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "sq.txt"), []byte("one\n"), 0o644))
	runGit(t, repo, "add", "sq.txt")
	runGit(t, repo, "commit", "-m", "sq 1")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "sq.txt"), []byte("one\ntwo\n"), 0o644))
	runGit(t, repo, "add", "sq.txt")
	runGit(t, repo, "commit", "-m", "sq 2")
	squashedSHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "checkout", "main")
	runGit(t, repo, "merge", "--squash", "squashed")
	runGit(t, repo, "commit", "-m", "squash squashed")
	// Advance main on an unrelated file to prove tree-equivalence handles later commits.
	require.NoError(t, os.WriteFile(filepath.Join(repo, "unrelated.txt"), []byte("later\n"), 0o644))
	runGit(t, repo, "add", "unrelated.txt")
	runGit(t, repo, "commit", "-m", "unrelated main change")
	mainAfterSquash := runGit(t, repo, "rev-parse", "main")

	res, err = EvaluateLanded(t.Context(), g, "squashed", squashedSHA, "main", mainAfterSquash)
	require.NoError(t, err)
	assert.True(t, res.Landed)
	assert.Equal(t, LandedBySquashMerge, res.Method)

	// 6. Rebase merge (cherry-picked commits onto an advanced main) IS landed.
	runGit(t, repo, "checkout", "-b", "rebased")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "rb.txt"), []byte("rb\n"), 0o644))
	runGit(t, repo, "add", "rb.txt")
	runGit(t, repo, "commit", "-m", "rebased commit")
	rebasedSHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "checkout", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "other.txt"), []byte("other\n"), 0o644))
	runGit(t, repo, "add", "other.txt")
	runGit(t, repo, "commit", "-m", "main moves before rebase")
	runGit(t, repo, "cherry-pick", rebasedSHA)
	mainAfterRebase := runGit(t, repo, "rev-parse", "main")

	res, err = EvaluateLanded(t.Context(), g, "rebased", rebasedSHA, "main", mainAfterRebase)
	require.NoError(t, err)
	assert.True(t, res.Landed)
	assert.Equal(t, LandedBySquashMerge, res.Method)

	// 7. Empty WIP commit MUST NOT be misclassified as squash-merged.
	runGit(t, repo, "checkout", "-b", "empty-wip")
	runGit(t, repo, "commit", "--allow-empty", "-m", "wip empty")
	emptySHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "checkout", "main")

	res, err = EvaluateLanded(t.Context(), g, "empty-wip", emptySHA, "main", mainAfterRebase)
	require.NoError(t, err)
	assert.False(t, res.Landed)
	assert.Equal(t, NotLanded, res.Reason)

	// 8. Unlanded feature branch MUST NOT be landed.
	runGit(t, repo, "checkout", "-b", "still-open")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "open.txt"), []byte("open\n"), 0o644))
	runGit(t, repo, "add", "open.txt")
	runGit(t, repo, "commit", "-m", "still open")
	openSHA := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "checkout", "main")

	res, err = EvaluateLanded(t.Context(), g, "still-open", openSHA, "main", mainAfterRebase)
	require.NoError(t, err)
	assert.False(t, res.Landed)
	assert.Equal(t, NotLanded, res.Reason)

	// 9. Branch with a cherry-picked ordinary commit PLUS a merge commit that
	// introduced unique resolution work MUST NOT be marked landed by git cherry.
	runGit(t, repo, "checkout", "-b", "merge-res-branch", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "part1.txt"), []byte("part1\n"), 0o644))
	runGit(t, repo, "add", "part1.txt")
	runGit(t, repo, "commit", "-m", "part1")
	part1SHA := runGit(t, repo, "rev-parse", "HEAD")

	runGit(t, repo, "checkout", "-b", "side-branch", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "side.txt"), []byte("side\n"), 0o644))
	runGit(t, repo, "add", "side.txt")
	runGit(t, repo, "commit", "-m", "side commit")

	runGit(t, repo, "checkout", "merge-res-branch")
	runGit(t, repo, "merge", "--no-ff", "--no-commit", "side-branch")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "unique-resolution.txt"), []byte("only here\n"), 0o644))
	runGit(t, repo, "add", "unique-resolution.txt")
	runGit(t, repo, "commit", "-m", "merge side with unique resolution")
	mergeBranchSHA := runGit(t, repo, "rev-parse", "HEAD")

	runGit(t, repo, "checkout", "main")
	runGit(t, repo, "cherry-pick", part1SHA)
	runGit(t, repo, "cherry-pick", "side-branch")
	mainAfterPicks := runGit(t, repo, "rev-parse", "main")

	res, err = EvaluateLanded(t.Context(), g, "merge-res-branch", mergeBranchSHA, "main", mainAfterPicks)
	require.NoError(t, err)
	assert.False(t, res.Landed, "unique merge-resolution work must not be classified as landed")
	assert.Equal(t, NotLanded, res.Reason)

	// 10. Unused kwt-created branch whose HEAD equals startCommit MUST be
	// excluded even if its tree matches base.
	runGit(t, repo, "branch", "unused-at-start", "merge-res-branch")
	runGit(t, repo, "config", "--local", git.StartCommitKey("unused-at-start"), mergeBranchSHA)
	res, err = EvaluateLanded(t.Context(), g, "unused-at-start", mergeBranchSHA, "main", mainAfterPicks)
	require.NoError(t, err)
	assert.False(t, res.Landed)
	assert.Equal(t, NoUniqueCommits, res.Reason)

	// 11. Whitespace-differing commit ('a b' vs 'ab') MUST NOT be treated as
	// landed by git cherry's default whitespace-ignoring patch-id.
	runGit(t, repo, "checkout", "-b", "ws-diff", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "ws.txt"), []byte("v = 'a b'\n"), 0o644))
	runGit(t, repo, "add", "ws.txt")
	runGit(t, repo, "commit", "-m", "ws branch")
	wsBranchSHA := runGit(t, repo, "rev-parse", "HEAD")

	runGit(t, repo, "checkout", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "ws.txt"), []byte("v = 'ab'\n"), 0o644))
	runGit(t, repo, "add", "ws.txt")
	runGit(t, repo, "commit", "-m", "ws main")
	mainAfterWS := runGit(t, repo, "rev-parse", "main")

	res, err = EvaluateLanded(t.Context(), g, "ws-diff", wsBranchSHA, "main", mainAfterWS)
	require.NoError(t, err)
	assert.False(t, res.Landed, "whitespace-different commit must not be marked landed")
	assert.Equal(t, NotLanded, res.Reason)

	// 12. Newly created branch pointing at an already-merged second-parent
	// commit MUST NOT be pruned before any commit is made on it, even after
	// being renamed.
	runGit(t, repo, "branch", "fresh-from-merged", noffSHA)
	res, err = EvaluateLanded(t.Context(), g, "fresh-from-merged", noffSHA, "main", mainAfterWS)
	require.NoError(t, err)
	assert.False(t, res.Landed)
	assert.Equal(t, NoUniqueCommits, res.Reason)

	runGit(t, repo, "branch", "-m", "fresh-from-merged", "renamed-from-merged")
	res, err = EvaluateLanded(t.Context(), g, "renamed-from-merged", noffSHA, "main", mainAfterWS)
	require.NoError(t, err)
	assert.False(t, res.Landed, "renaming a freshly created branch must not make it eligible")
	assert.Equal(t, NoUniqueCommits, res.Reason)

	// 13. Apply/revert/reapply where base lacks the final reapply MUST NOT be
	// marked landed.
	runGit(t, repo, "checkout", "-b", "reapply-branch", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "toggle.txt"), []byte("on\n"), 0o644))
	runGit(t, repo, "add", "toggle.txt")
	runGit(t, repo, "commit", "-m", "apply")
	applySHA := runGit(t, repo, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "toggle.txt"), []byte("off\n"), 0o644))
	runGit(t, repo, "add", "toggle.txt")
	runGit(t, repo, "commit", "-m", "revert")
	revertSHA := runGit(t, repo, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "toggle.txt"), []byte("on\n"), 0o644))
	runGit(t, repo, "add", "toggle.txt")
	runGit(t, repo, "commit", "-m", "reapply")
	reapplySHA := runGit(t, repo, "rev-parse", "HEAD")

	runGit(t, repo, "checkout", "main")
	runGit(t, repo, "cherry-pick", applySHA)
	runGit(t, repo, "cherry-pick", revertSHA)
	mainAfterRevert := runGit(t, repo, "rev-parse", "main")

	res, err = EvaluateLanded(t.Context(), g, "reapply-branch", reapplySHA, "main", mainAfterRevert)
	require.NoError(t, err)
	assert.False(t, res.Landed, "reapplied change absent from main must not be marked landed")
	assert.Equal(t, NotLanded, res.Reason)
}

func TestResolveProjectBasePrefersUpstreamForkParent(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	upstream := filepath.Join(dir, "upstream.git")
	fork := filepath.Join(dir, "fork.git")
	local := filepath.Join(dir, "local")

	runGit(t, dir, "init", "--bare", "-b", "main", upstream)
	runGit(t, dir, "clone", upstream, local)
	require.NoError(t, os.WriteFile(filepath.Join(local, "a.txt"), []byte("a\n"), 0o644))
	runGit(t, local, "add", "a.txt")
	runGit(t, local, "commit", "-m", "init")
	runGit(t, local, "push", "-u", "origin", "main")

	// Clone upstream into a stale fork, then repoint local's origin to fork and
	// add upstream as the real fork parent.
	runGit(t, dir, "clone", "--bare", upstream, fork)
	runGit(t, local, "remote", "rename", "origin", "upstream")
	runGit(t, local, "remote", "add", "origin", fork)
	runGit(t, local, "fetch", "origin")
	runGit(t, local, "fetch", "upstream")

	// Make a feature branch and squash-merge it into upstream (NOT origin!).
	runGit(t, local, "checkout", "-b", "feat")
	require.NoError(t, os.WriteFile(filepath.Join(local, "feat.txt"), []byte("feat\n"), 0o644))
	runGit(t, local, "add", "feat.txt")
	runGit(t, local, "commit", "-m", "feat work")
	featSHA := runGit(t, local, "rev-parse", "HEAD")

	// Squash into upstream via a separate clone.
	upClone := filepath.Join(dir, "up-clone")
	runGit(t, dir, "clone", upstream, upClone)
	require.NoError(t, os.WriteFile(filepath.Join(upClone, "feat.txt"), []byte("feat\n"), 0o644))
	runGit(t, upClone, "add", "feat.txt")
	runGit(t, upClone, "commit", "-m", "feat (#1)")
	runGit(t, upClone, "push", "origin", "main")
	runGit(t, local, "fetch", "upstream")

	g := git.NewForInventory(t.Context(), local, nil)
	baseRef, baseOID, err := ResolveProjectBase(t.Context(), g, "")
	require.NoError(t, err)
	assert.Equal(t, "upstream/main", baseRef)

	res, err := EvaluateLanded(t.Context(), g, "feat", featSHA, baseRef, baseOID)
	require.NoError(t, err)
	assert.True(t, res.Landed)
	assert.Equal(t, LandedBySquashMerge, res.Method)
}

func TestEvaluateLandedRejectsUnlandedBranchUnderMergeOursDriver(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	runGit(t, repo, "init", "-b", "main")
	runGit(t, repo, "config", "merge.ours.driver", "true")
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("keep.txt merge=ours\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(repo, "keep.txt"), []byte("base\n"), 0o644))
	runGit(t, repo, "add", ".gitattributes", "keep.txt")
	runGit(t, repo, "commit", "-m", "init with merge=ours")

	// Branch modifies keep.txt (unlanded work).
	runGit(t, repo, "checkout", "-b", "unlanded-ours")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "keep.txt"), []byte("feature-change\n"), 0o644))
	runGit(t, repo, "add", "keep.txt")
	runGit(t, repo, "commit", "-m", "unlanded edit to keep.txt")
	branchSHA := runGit(t, repo, "rev-parse", "HEAD")

	// Main ALSO modifies keep.txt differently so merge=ours would silently keep main's version!
	runGit(t, repo, "checkout", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "keep.txt"), []byte("main-change\n"), 0o644))
	runGit(t, repo, "add", "keep.txt")
	runGit(t, repo, "commit", "-m", "main edit to keep.txt")
	mainSHA := runGit(t, repo, "rev-parse", "main")

	g := git.NewForInventory(t.Context(), repo, nil)
	res, err := EvaluateLanded(t.Context(), g, "unlanded-ours", branchSHA, "main", mainSHA)
	require.NoError(t, err)
	assert.False(t, res.Landed, "merge=ours driver must NEVER make an unlanded branch look squash-merged")
	assert.Equal(t, NotLanded, res.Reason)
}

func TestEvaluateLandedIsolatesMergeDefaultUncommittedAttributesAndRenormalize(t *testing.T) {
	// 1. merge.default=ours + merge.ours.driver=true without any .gitattributes.
	t.Run("merge.default=ours", func(t *testing.T) {
		repo := initLandedRepo(t)
		runGit(t, repo, "config", "merge.ours.driver", "true")
		runGit(t, repo, "config", "merge.default", "ours")

		runGit(t, repo, "checkout", "-b", "unlanded")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("branch\n"), 0o644))
		runGit(t, repo, "add", "base.txt")
		runGit(t, repo, "commit", "-m", "branch edit")
		branchSHA := runGit(t, repo, "rev-parse", "HEAD")

		runGit(t, repo, "checkout", "main")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("main\n"), 0o644))
		runGit(t, repo, "add", "base.txt")
		runGit(t, repo, "commit", "-m", "main edit")
		mainSHA := runGit(t, repo, "rev-parse", "main")

		g := git.NewForInventory(t.Context(), repo, nil)
		res, err := EvaluateLanded(t.Context(), g, "unlanded", branchSHA, "main", mainSHA)
		require.NoError(t, err)
		assert.False(t, res.Landed)
		assert.Equal(t, NotLanded, res.Reason)
	})

	// 2. Uncommitted .gitattributes in primary checkout must not affect merge-tree.
	t.Run("uncommitted primary gitattributes", func(t *testing.T) {
		repo := initLandedRepo(t)
		runGit(t, repo, "config", "merge.ours.driver", "true")

		runGit(t, repo, "checkout", "-b", "unlanded")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("branch\n"), 0o644))
		runGit(t, repo, "add", "base.txt")
		runGit(t, repo, "commit", "-m", "branch edit")
		branchSHA := runGit(t, repo, "rev-parse", "HEAD")

		runGit(t, repo, "checkout", "main")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("main\n"), 0o644))
		runGit(t, repo, "add", "base.txt")
		runGit(t, repo, "commit", "-m", "main edit")
		mainSHA := runGit(t, repo, "rev-parse", "main")

		// Dirty primary checkout with uncommitted .gitattributes.
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* merge=ours\n"), 0o644))

		g := git.NewForInventory(t.Context(), repo, nil)
		res, err := EvaluateLanded(t.Context(), g, "unlanded", branchSHA, "main", mainSHA)
		require.NoError(t, err)
		assert.False(t, res.Landed)
		assert.Equal(t, NotLanded, res.Reason)
	})

	// 3. Ambiguous base branch (primary checkout on "testing", no main/master) refuses to guess.
	t.Run("ambiguous default base", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		repo := filepath.Join(dir, "repo")
		require.NoError(t, os.MkdirAll(repo, 0o755))
		runGit(t, repo, "init", "-b", "trunk")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644))
		runGit(t, repo, "add", ".")
		runGit(t, repo, "commit", "-m", "init")
		runGit(t, repo, "checkout", "-b", "testing")

		g := git.NewForInventory(t.Context(), repo, nil)
		_, _, err = ResolveProjectBase(t.Context(), g, "")
		require.Error(t, err)
	})

	// 4. GIT_ATTR_SOURCE pointing to an alternate tree with merge=ours must not affect evaluation.
	t.Run("GIT_ATTR_SOURCE ignored", func(t *testing.T) {
		repo := initLandedRepo(t)
		runGit(t, repo, "config", "merge.ours.driver", "true")

		runGit(t, repo, "checkout", "-b", "attr-holder")
		require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* merge=ours\n"), 0o644))
		runGit(t, repo, "add", ".gitattributes")
		runGit(t, repo, "commit", "-m", "attr tree")
		attrSHA := runGit(t, repo, "rev-parse", "HEAD")

		runGit(t, repo, "checkout", "-b", "unlanded", "main")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("branch\n"), 0o644))
		runGit(t, repo, "add", "base.txt")
		runGit(t, repo, "commit", "-m", "branch edit")
		branchSHA := runGit(t, repo, "rev-parse", "HEAD")

		runGit(t, repo, "checkout", "main")
		require.NoError(t, os.WriteFile(filepath.Join(repo, "base.txt"), []byte("main\n"), 0o644))
		runGit(t, repo, "add", "base.txt")
		runGit(t, repo, "commit", "-m", "main edit")
		mainSHA := runGit(t, repo, "rev-parse", "main")

		t.Setenv("GIT_ATTR_SOURCE", attrSHA)
		g := git.NewForInventory(t.Context(), repo, nil)
		res, err := EvaluateLanded(t.Context(), g, "unlanded", branchSHA, "main", mainSHA)
		require.NoError(t, err)
		assert.False(t, res.Landed)
		assert.Equal(t, NotLanded, res.Reason)
	})

	// 5. Ambiguous explicit base (both branch and tag named "release") must be rejected.
	t.Run("ambiguous explicit base", func(t *testing.T) {
		repo := initLandedRepo(t)
		runGit(t, repo, "branch", "release", "main")
		runGit(t, repo, "tag", "release", "main")

		g := git.NewForInventory(t.Context(), repo, nil)
		_, _, err := ResolveProjectBase(t.Context(), g, "release")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ambiguous")
	})
}
