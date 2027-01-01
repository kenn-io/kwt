package prunepolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.kenn.io/kwt/internal/git"
)

// LandedMethod names the local Git check that proved a branch's work landed on base.
type LandedMethod string

const (
	LandedByMergeCommit LandedMethod = "merge_commit"
	LandedByAncestor    LandedMethod = "ancestor"
	LandedBySquashMerge LandedMethod = "squash_merge"
	LandedByRebaseMerge LandedMethod = "rebase_merge"
)

// LandedResult describes whether a branch's work has landed on the resolved base ref.
type LandedResult struct {
	Landed       bool
	Method       LandedMethod
	Reason       Reason
	Message      string
	BaseRef      string
	BaseOID      string
	HeadOID      string
	UpstreamGone bool
}

// ResolveProjectBase chooses the real base reference to compare worktrees against.
// When explicitBase is non-empty, it is verified directly. Otherwise, in fork
// workflows with an "upstream" remote, upstream's default branch takes priority
// over "origin" so squash-merges into the fork parent are detected accurately.
func ResolveProjectBase(ctx context.Context, repoGit *git.Git, explicitBase string) (refName, oid string, err error) {
	if explicitBase = strings.TrimSpace(explicitBase); explicitBase != "" {
		resolved, err := repoGit.RunWithContext(ctx, "rev-parse", "--verify", "--quiet", explicitBase+"^{commit}")
		if err != nil {
			return "", "", fmt.Errorf("base reference %q could not be resolved: %w", explicitBase, err)
		}
		return explicitBase, strings.TrimSpace(resolved), nil
	}

	// 1. Fork parent ("upstream") default branch if present.
	if name, sha, ok := resolveRemoteDefaultRef(ctx, repoGit, "upstream"); ok {
		return name, sha, nil
	}
	// 2. Origin default branch if present.
	if name, sha, ok := resolveRemoteDefaultRef(ctx, repoGit, "origin"); ok {
		return name, sha, nil
	}
	// 3. Local default branch (main, master, or primary checkout's current branch).
	for _, candidate := range []string{"refs/heads/main", "refs/heads/master"} {
		if sha, err := repoGit.RunWithContext(ctx, "rev-parse", "--verify", "--quiet", candidate+"^{commit}"); err == nil {
			return strings.TrimPrefix(candidate, "refs/heads/"), strings.TrimSpace(sha), nil
		}
	}
	sym, err := repoGit.RunWithContext(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err == nil && strings.TrimSpace(sym) != "" {
		branch := strings.TrimSpace(sym)
		if sha, shaErr := repoGit.RunWithContext(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}"); shaErr == nil {
			return branch, strings.TrimSpace(sha), nil
		}
	}
	return "", "", fmt.Errorf("could not determine default base branch")
}

func resolveRemoteDefaultRef(ctx context.Context, repoGit *git.Git, remote string) (string, string, bool) {
	if sym, err := repoGit.RunWithContext(ctx, "symbolic-ref", "--quiet", "refs/remotes/"+remote+"/HEAD"); err == nil {
		ref := strings.TrimSpace(sym)
		if sha, shaErr := repoGit.RunWithContext(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); shaErr == nil {
			return strings.TrimPrefix(ref, "refs/remotes/"), strings.TrimSpace(sha), true
		}
	}
	for _, branch := range []string{"main", "master"} {
		ref := "refs/remotes/" + remote + "/" + branch
		if sha, err := repoGit.RunWithContext(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			return remote + "/" + branch, strings.TrimSpace(sha), true
		}
	}
	return "", "", false
}

// EvaluateLanded determines whether branch/headOID has landed on baseOID using
// local Git history alone:
//  1. Ancestry (excluding brand-new branches with no unique commits).
//  2. Squash-merge equivalence via `git merge-tree --write-tree` (requiring
//     the branch to actually differ in tree from its merge-base so empty WIP
//     commits are not misclassified).
//  3. Rebase-merge patch equivalence via `git cherry`.
//
// A deleted upstream branch is recorded as a hint only and never marks work
// landed on its own.
func EvaluateLanded(
	ctx context.Context,
	repoGit *git.Git,
	branch, headOID, baseRef, baseOID string,
) (LandedResult, error) {
	res := LandedResult{
		BaseRef: baseRef,
		BaseOID: baseOID,
		HeadOID: headOID,
	}
	if branch == "" {
		res.Reason = DetachedWorktree
		res.Message = "detached worktree has no branch to compare against base"
		return res, nil
	}
	if branch == baseRef || strings.HasSuffix(baseRef, "/"+branch) && headOID == baseOID {
		// Check whether this branch IS the base branch itself (not merely a new
		// feature branch at the same commit).
		if branch == baseRef {
			res.Reason = NoUniqueCommits
			res.Message = fmt.Sprintf("branch %s is the base branch", branch)
			return res, nil
		}
	}

	res.UpstreamGone = isUpstreamGone(ctx, repoGit, branch)
	startCommit := readStartCommit(ctx, repoGit, branch)

	// Exclude brand-new branches that have never advanced past their creation
	// point (either recorded in kwt's start commit or shown by a single
	// "branch: Created from" reflog entry) before checking any landed heuristic.
	if (startCommit != "" && startCommit == headOID) || isFreshlyCreatedBranch(ctx, repoGit, branch) {
		res.Reason = NoUniqueCommits
		res.Message = fmt.Sprintf("branch %s has no commits since it was created", branch)
		return res, nil
	}

	// Stage 1: Ancestry check. Only treat ancestry as landed when HEAD is NOT
	// on base's first-parent chain (meaning it entered base through a merge
	// commit). A branch sitting on base's first-parent history (whether newly
	// created or merely fast-forwarded to base) has no unique proof of landing.
	if _, err := repoGit.RunWithContext(ctx, "merge-base", "--is-ancestor", headOID, baseOID); err == nil {
		onFirstParent, err := isOnFirstParentChain(ctx, repoGit, headOID, baseOID)
		if err != nil {
			return res, err
		}
		if !onFirstParent {
			res.Landed = true
			res.Method = LandedByMergeCommit
			res.Reason = EligibleLanded
			res.Message = fmt.Sprintf("branch %s was merged into %s", branch, baseRef)
			return res, nil
		}
		res.Reason = NoUniqueCommits
		res.Message = fmt.Sprintf("branch %s has no commits beyond %s's first-parent history", branch, baseRef)
		return res, nil
	}

	// Stage 2: Squash-merge check — would merging HEAD into base produce the
	// exact same tree as base? First verify the branch actually changed files
	// relative to its fork point so empty commits don't look squash-merged, and
	// refuse Stage 2 whenever custom merge attributes (such as `merge=ours`)
	// could silently discard unlanded changes during `git merge-tree`.
	mergeBaseOut, err := repoGit.RunWithContext(ctx, "merge-base", baseOID, headOID)
	if err == nil {
		mergeBase := strings.TrimSpace(mergeBaseOut)
		headTree, headTreeErr := repoGit.RunWithContext(ctx, "rev-parse", headOID+"^{tree}")
		mbTree, mbTreeErr := repoGit.RunWithContext(ctx, "rev-parse", mergeBase+"^{tree}")
		baseTree, baseTreeErr := repoGit.RunWithContext(ctx, "rev-parse", baseOID+"^{tree}")
		if headTreeErr == nil && mbTreeErr == nil && baseTreeErr == nil &&
			strings.TrimSpace(headTree) != strings.TrimSpace(mbTree) &&
			!hasCustomMergeAttribute(ctx, repoGit, baseOID, headOID, mergeBase) {
			if mergeTreeOut, mtErr := repoGit.RunWithContext(ctx, "-c", "core.attributesFile=/dev/null", "merge-tree", "--write-tree", baseOID, headOID); mtErr == nil {
				firstLine, _, _ := strings.Cut(strings.TrimSpace(mergeTreeOut), "\n")
				if strings.TrimSpace(firstLine) == strings.TrimSpace(baseTree) {
					res.Landed = true
					res.Method = LandedBySquashMerge
					res.Reason = EligibleLanded
					res.Message = fmt.Sprintf("changes on %s are already present in %s (squash merge)", branch, baseRef)
					return res, nil
				}
			}
		}
	}

	// Stage 3: Rebase-merge check via `git cherry` + verbatim patch-id verification.
	// git cherry ignores merge commits AND ignores whitespace in patch-ids, so:
	// 1. Refuse when base..HEAD contains merge commits whose resolution work
	//    was not proven present by Stage 2.
	// 2. Verify every commit in base..HEAD matches a commit in mergeBase..base
	//    under `git patch-id --verbatim` so whitespace changes are never lost.
	mergeCountOut, mergeCountErr := repoGit.RunWithContext(ctx, "rev-list", "--merges", "--count", baseOID+".."+headOID)
	hasMerges := mergeCountErr != nil || strings.TrimSpace(mergeCountOut) != "0"
	if !hasMerges {
		cherryOut, err := repoGit.RunWithContext(ctx, "cherry", baseOID, headOID)
		if err == nil {
			trimmed := strings.TrimSpace(cherryOut)
			if trimmed != "" {
				var branchCommits []string
				allEquivalent := true
				for line := range strings.SplitSeq(trimmed, "\n") {
					line = strings.TrimSpace(line)
					if line == "" {
						continue
					}
					sha, ok := strings.CutPrefix(line, "- ")
					if !ok || strings.TrimSpace(sha) == "" {
						allEquivalent = false
						break
					}
					branchCommits = append(branchCommits, strings.TrimSpace(sha))
				}
				if allEquivalent && len(branchCommits) > 0 && verbatimPatchesPresent(ctx, repoGit, baseOID, headOID, branchCommits) {
					res.Landed = true
					res.Method = LandedByRebaseMerge
					res.Reason = EligibleLanded
					res.Message = fmt.Sprintf("all commits on %s have patch-equivalent commits in %s (rebase merge)", branch, baseRef)
					return res, nil
				}
			}
		}
	}

	res.Reason = NotLanded
	res.Message = fmt.Sprintf("branch %s has commits not yet landed in %s", branch, baseRef)
	return res, nil
}

func readStartCommit(ctx context.Context, repoGit *git.Git, branch string) string {
	out, err := repoGit.RunWithContext(ctx, "config", "--local", "--get", git.StartCommitKey(branch))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// isFreshlyCreatedBranch checks the branch reflog for a branch that has only
// its single initial "branch: Created from ..." entry and no subsequent work.
func isFreshlyCreatedBranch(ctx context.Context, repoGit *git.Git, branch string) bool {
	out, err := repoGit.RunWithContext(ctx, "log", "-g", "--format=%gs", "-n", "2", "refs/heads/"+branch)
	if err != nil {
		return false
	}
	var entries []string
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			entries = append(entries, trimmed)
		}
	}
	return len(entries) == 1 && strings.HasPrefix(entries[0], "branch: Created from")
}

// verbatimPatchesPresent verifies that every commit in branchCommits has a
// verbatim (whitespace-sensitive) patch-id match among commits in
// mergeBase..baseOID.
func verbatimPatchesPresent(ctx context.Context, repoGit *git.Git, baseOID, headOID string, branchCommits []string) bool {
	mergeBaseOut, err := repoGit.RunWithContext(ctx, "merge-base", baseOID, headOID)
	if err != nil {
		return false
	}
	mergeBase := strings.TrimSpace(mergeBaseOut)
	baseRangeOut, err := repoGit.RunWithContext(ctx, "rev-list", "--no-merges", mergeBase+".."+baseOID)
	if err != nil {
		return false
	}
	basePatchIDs := make(map[string]bool)
	for sha := range strings.SplitSeq(strings.TrimSpace(baseRangeOut), "\n") {
		sha = strings.TrimSpace(sha)
		if sha == "" {
			continue
		}
		if pid, ok := verbatimCommitPatchID(ctx, repoGit, sha); ok {
			basePatchIDs[pid] = true
		}
	}
	for _, sha := range branchCommits {
		pid, ok := verbatimCommitPatchID(ctx, repoGit, sha)
		if !ok || !basePatchIDs[pid] {
			return false
		}
	}
	return true
}

func verbatimCommitPatchID(ctx context.Context, repoGit *git.Git, sha string) (string, bool) {
	diffOut, err := repoGit.RunWithContext(ctx, "diff-tree", "-p", "--binary", sha)
	if err != nil || strings.TrimSpace(diffOut) == "" {
		return "", false
	}
	var out bytes.Buffer
	if err := repoGit.RunWithStdinToWriter(ctx, strings.NewReader(diffOut), &out, "patch-id", "--verbatim"); err != nil {
		return "", false
	}
	fields := strings.Fields(out.String())
	if len(fields) == 0 || fields[0] == "" {
		return "", false
	}
	return fields[0], true
}

func isOnFirstParentChain(ctx context.Context, repoGit *git.Git, headOID, baseOID string) (bool, error) {
	if headOID == baseOID {
		return true, nil
	}
	// Restrict walk to headOID^..baseOID? Better: rev-list --first-parent
	// baseOID ^headOID^@ stops right at headOID's parents! Even simpler:
	// walk first-parent commits of baseOID excluding parents of headOID, and
	// check whether headOID itself appears in the list.
	out, err := repoGit.RunWithContext(ctx, "rev-list", "--first-parent", baseOID, "^"+headOID+"^@")
	if err != nil {
		// Root commit has no parents; fall back to full first-parent list.
		out, err = repoGit.RunWithContext(ctx, "rev-list", "--first-parent", baseOID)
		if err != nil {
			return false, fmt.Errorf("walk first-parent history of %s: %w", baseOID, err)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) == headOID {
			return true, nil
		}
	}
	return false, nil
}

func isUpstreamGone(ctx context.Context, repoGit *git.Git, branch string) bool {
	remote, err := repoGit.RunWithContext(ctx, "config", "--get", "branch."+branch+".remote")
	if err != nil || strings.TrimSpace(remote) == "" {
		return false
	}
	mergeRef, err := repoGit.RunWithContext(ctx, "config", "--get", "branch."+branch+".merge")
	if err != nil {
		return false
	}
	upstreamBranch, ok := strings.CutPrefix(strings.TrimSpace(mergeRef), "refs/heads/")
	if !ok || upstreamBranch == "" {
		return false
	}
	remoteRef := "refs/remotes/" + strings.TrimSpace(remote) + "/" + upstreamBranch
	_, err = repoGit.RunWithContext(ctx, "rev-parse", "--verify", "--quiet", remoteRef)
	return err != nil
}

// hasCustomMergeAttribute reports whether any merge-relevant attributes file
// (any .gitattributes in baseOID, headOID, or their merge bases, or
// $GIT_COMMON_DIR/info/attributes) configures a `merge` attribute rule.
// Fails closed (returns true) on read or Git errors so Stage 2 never trusts
// `git merge-tree` when custom merge behavior cannot be ruled out.
func hasCustomMergeAttribute(ctx context.Context, repoGit *git.Git, baseOID, headOID, mergeBase string) bool {
	commonDirOut, err := repoGit.RunWithContext(ctx, "rev-parse", "--git-common-dir")
	if err != nil {
		return true
	}
	commonDir := strings.TrimSpace(commonDirOut)
	if commonDir == "" {
		return true
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repoGit.WorkDir(), commonDir)
	}
	infoAttrs := filepath.Join(commonDir, "info", "attributes")
	if data, err := os.ReadFile(infoAttrs); err == nil {
		if attributesHaveMergeRule(string(data)) {
			return true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return true
	}

	commits := []string{baseOID, headOID}
	if allMB, mbErr := repoGit.RunWithContext(ctx, "merge-base", "--all", baseOID, headOID); mbErr == nil {
		for line := range strings.SplitSeq(strings.TrimSpace(allMB), "\n") {
			if oid := strings.TrimSpace(line); oid != "" {
				commits = append(commits, oid)
			}
		}
	} else if mergeBase != "" {
		commits = append(commits, mergeBase)
	}

	seenCommits := make(map[string]struct{}, len(commits))
	seenBlobs := make(map[string]struct{})
	for _, commit := range commits {
		if commit == "" {
			continue
		}
		if _, ok := seenCommits[commit]; ok {
			continue
		}
		seenCommits[commit] = struct{}{}

		treeOut, err := repoGit.RunWithContext(ctx, "ls-tree", "-r", "-z", "--full-name", commit)
		if err != nil {
			return true
		}
		for entry := range strings.SplitSeq(treeOut, "\x00") {
			if entry == "" {
				continue
			}
			meta, filePath, ok := strings.Cut(entry, "\t")
			if !ok {
				continue
			}
			if path.Base(filePath) != ".gitattributes" {
				continue
			}
			fields := strings.Fields(meta)
			if len(fields) < 3 || fields[1] != "blob" {
				// Symlink or unexpected object at .gitattributes: fail closed.
				return true
			}
			blobOID := fields[2]
			if _, ok := seenBlobs[blobOID]; ok {
				continue
			}
			seenBlobs[blobOID] = struct{}{}
			content, err := repoGit.RunWithContext(ctx, "cat-file", "blob", blobOID)
			if err != nil {
				return true
			}
			if attributesHaveMergeRule(content) {
				return true
			}
		}
	}
	return false
}

func attributesHaveMergeRule(content string) bool {
	for rawLine := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, tok := range fields[1:] {
			if tok == "merge" || tok == "-merge" || tok == "!merge" || strings.HasPrefix(tok, "merge=") {
				return true
			}
		}
	}
	return false
}
