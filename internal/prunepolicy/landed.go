package prunepolicy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"go.kenn.io/kwt/internal/git"
)

// LandedMethod names the local Git check that proved a branch's work landed on base.
type LandedMethod string

const (
	LandedByMergeCommit LandedMethod = "merge_commit"
	LandedBySquashMerge LandedMethod = "squash_merge"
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

func isolatedLandedGit(repoGit *git.Git) *git.Git {
	return repoGit.WithoutEnv("GIT_ATTR_SOURCE", "GIT_REPLACE_REF_BASE", "GIT_NO_REPLACE_OBJECTS")
}

// ResolveProjectBase chooses the base reference to compare worktrees against.
// When explicitBase is non-empty, it is verified directly and rejected if
// ambiguous (for example, matching both a branch and a tag). Otherwise, in fork
// workflows with an "upstream" remote, upstream's default branch takes priority
// over "origin" so squash-merges into the fork parent are detected accurately.
// If no unambiguous default branch can be identified, an error is returned
// instead of guessing from whatever branch the primary checkout happens to be on.
func ResolveProjectBase(ctx context.Context, repoGit *git.Git, explicitBase string) (refName, oid string, err error) {
	repoGit = isolatedLandedGit(repoGit)
	if explicitBase = strings.TrimSpace(explicitBase); explicitBase != "" {
		resolvedRef, resolvedOID, err := resolveExplicitBaseRef(ctx, repoGit, explicitBase)
		if err != nil {
			return "", "", err
		}
		return resolvedRef, resolvedOID, nil
	}

	// 1. Fork parent ("upstream") default branch if unambiguous.
	if name, sha, ok, ambigErr := resolveRemoteDefaultRef(ctx, repoGit, "upstream"); ambigErr != nil {
		return "", "", ambigErr
	} else if ok {
		return name, sha, nil
	}
	// 2. Origin default branch if unambiguous.
	if name, sha, ok, ambigErr := resolveRemoteDefaultRef(ctx, repoGit, "origin"); ambigErr != nil {
		return "", "", ambigErr
	} else if ok {
		return name, sha, nil
	}
	// 3. Unambiguous local main or master branch (never fall back to an arbitrary
	// primary-checkout branch such as "testing").
	var localMatches []struct {
		name string
		sha  string
	}
	for _, candidate := range []string{"main", "master"} {
		if sha, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", "--verify", "--quiet", "refs/heads/"+candidate+"^{commit}"); err == nil {
			localMatches = append(localMatches, struct {
				name string
				sha  string
			}{name: candidate, sha: strings.TrimSpace(sha)})
		}
	}
	if len(localMatches) == 1 {
		return localMatches[0].name, localMatches[0].sha, nil
	}
	if len(localMatches) > 1 {
		return "", "", fmt.Errorf("multiple local default branch candidates exist (main, master); pass --base <ref>")
	}
	return "", "", fmt.Errorf("could not determine default base branch unambiguously; pass --base <ref>")
}

func resolveExplicitBaseRef(ctx context.Context, repoGit *git.Git, explicitBase string) (string, string, error) {
	if !strings.HasPrefix(explicitBase, "refs/") && explicitBase != "HEAD" {
		patterns := []string{
			"refs/" + explicitBase,
			"refs/tags/" + explicitBase,
			"refs/heads/" + explicitBase,
			"refs/remotes/" + explicitBase,
			"refs/remotes/" + explicitBase + "/HEAD",
		}
		args := append([]string{"--no-replace-objects", "for-each-ref", "--format=%(refname)"}, patterns...)
		if out, err := repoGit.RunWithContext(ctx, args...); err == nil {
			var matches []string
			seen := make(map[string]struct{})
			for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
				ref := strings.TrimSpace(line)
				if ref == "" {
					continue
				}
				if _, ok := seen[ref]; !ok {
					seen[ref] = struct{}{}
					matches = append(matches, ref)
				}
			}
			if len(matches) > 1 {
				return "", "", fmt.Errorf("base reference %q is ambiguous (%s); pass a full ref name", explicitBase, strings.Join(matches, ", "))
			}
			if len(matches) == 1 {
				sha, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", "--verify", "--quiet", matches[0]+"^{commit}")
				if err != nil {
					return "", "", fmt.Errorf("base reference %q could not be resolved: %w", explicitBase, err)
				}
				return explicitBase, strings.TrimSpace(sha), nil
			}
		}
	}
	resolved, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", "--verify", "--quiet", explicitBase+"^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("base reference %q could not be resolved: %w", explicitBase, err)
	}
	return explicitBase, strings.TrimSpace(resolved), nil
}

func resolveRemoteDefaultRef(ctx context.Context, repoGit *git.Git, remote string) (string, string, bool, error) {
	if sym, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "symbolic-ref", "--quiet", "refs/remotes/"+remote+"/HEAD"); err == nil {
		ref := strings.TrimSpace(sym)
		if sha, shaErr := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", "--verify", "--quiet", ref+"^{commit}"); shaErr == nil {
			return strings.TrimPrefix(ref, "refs/remotes/"), strings.TrimSpace(sha), true, nil
		}
	}
	var matches []struct {
		name string
		sha  string
	}
	for _, branch := range []string{"main", "master"} {
		ref := "refs/remotes/" + remote + "/" + branch
		if sha, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			matches = append(matches, struct {
				name string
				sha  string
			}{name: remote + "/" + branch, sha: strings.TrimSpace(sha)})
		}
	}
	if len(matches) == 1 {
		return matches[0].name, matches[0].sha, true, nil
	}
	if len(matches) > 1 {
		return "", "", false, fmt.Errorf("remote %s has both main and master without %s/HEAD; pass --base <ref>", remote, remote)
	}
	return "", "", false, nil
}

// EvaluateLanded determines whether branch/headOID has landed on baseOID using
// local Git history alone:
//  1. Non-first-parent ancestry (merge commits), requiring proof that the
//     branch advanced beyond its starting commit.
//  2. Isolated tree-equivalent merge simulation via `git merge-tree --write-tree`
//     (Git 2.38+), which proves that squash-merged or cleanly rebased changes
//     are already present in base's tree. Disabled whenever merge config or
//     attributes could alter merge outcomes.
//
// A deleted upstream branch is recorded as a hint only and never marks work
// landed on its own.
func EvaluateLanded(
	ctx context.Context,
	repoGit *git.Git,
	branch, headOID, baseRef, baseOID string,
) (LandedResult, error) {
	repoGit = isolatedLandedGit(repoGit)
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
	if branch == baseRef {
		res.Reason = NoUniqueCommits
		res.Message = fmt.Sprintf("branch %s is the base branch", branch)
		return res, nil
	}

	res.UpstreamGone = isUpstreamGone(ctx, repoGit, branch)
	startCommit := readStartCommit(ctx, repoGit, branch)

	// Exclude branches that have never advanced past their creation point
	// (including renamed branches whose reflog entries all sit at headOID).
	if startCommit != "" && startCommit == headOID {
		res.Reason = NoUniqueCommits
		res.Message = fmt.Sprintf("branch %s has no commits since it was created", branch)
		return res, nil
	}
	reflogState := inspectBranchReflog(ctx, repoGit, branch, headOID)
	if reflogState == reflogUnchanged {
		res.Reason = NoUniqueCommits
		res.Message = fmt.Sprintf("branch %s has no commits since it was created", branch)
		return res, nil
	}

	// Stage 1: Non-first-parent ancestry check (merge commits).
	// A branch sitting on base's first-parent history has no proof of landing.
	// A branch at a historical merged second-parent commit also requires proof
	// (via kwt-start-commit or reflog) that commits were actually made on it.
	if _, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "merge-base", "--is-ancestor", headOID, baseOID); err == nil {
		onFirstParent, err := isOnFirstParentChain(ctx, repoGit, headOID, baseOID)
		if err != nil {
			return res, err
		}
		if onFirstParent {
			res.Reason = NoUniqueCommits
			res.Message = fmt.Sprintf("branch %s has no commits beyond %s's first-parent history", branch, baseRef)
			return res, nil
		}
		if startCommit == "" && reflogState != reflogAdvanced {
			res.Reason = NoUniqueCommits
			res.Message = fmt.Sprintf("branch %s has no reflog or start-commit proof of work beyond creation", branch)
			return res, nil
		}
		res.Landed = true
		res.Method = LandedByMergeCommit
		res.Reason = EligibleLanded
		res.Message = fmt.Sprintf("branch %s was merged into %s", branch, baseRef)
		return res, nil
	}

	// Stage 2: Isolated tree-equivalence check — would merging HEAD into base
	// under clean default merge semantics produce the exact same tree as base?
	// Covers both squash merges and cleanly rebased branches without trusting
	// hunk-position-blind patch IDs.
	commonDir, commonErr := resolveCommonDir(ctx, repoGit)
	mergeBaseOut, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "merge-base", baseOID, headOID)
	if commonErr == nil && err == nil {
		mergeBase := strings.TrimSpace(mergeBaseOut)
		headTree, headTreeErr := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", headOID+"^{tree}")
		mbTree, mbTreeErr := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", mergeBase+"^{tree}")
		baseTree, baseTreeErr := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-parse", baseOID+"^{tree}")
		if headTreeErr == nil && mbTreeErr == nil && baseTreeErr == nil &&
			strings.TrimSpace(headTree) != strings.TrimSpace(mbTree) &&
			!hasCustomMergeConfig(ctx, repoGit) &&
			!hasCustomMergeAttribute(ctx, repoGit, commonDir, baseOID, headOID, mergeBase) {
			mergeTreeOut, mtErr := repoGit.RunWithContext(
				ctx,
				"--no-replace-objects",
				"-C", commonDir,
				"--git-dir=.",
				"-c", "core.bare=true",
				"-c", "core.attributesFile=/dev/null",
				"-c", "attr.tree=",
				"-c", "merge.default=",
				"-c", "merge.renormalize=false",
				"-c", "core.autocrlf=false",
				"merge-tree", "--write-tree", baseOID, headOID,
			)
			if mtErr == nil {
				firstLine, _, _ := strings.Cut(strings.TrimSpace(mergeTreeOut), "\n")
				if strings.TrimSpace(firstLine) == strings.TrimSpace(baseTree) {
					res.Landed = true
					res.Method = LandedBySquashMerge
					res.Reason = EligibleLanded
					res.Message = fmt.Sprintf("changes on %s are already present in %s", branch, baseRef)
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

type branchReflogState uint8

const (
	reflogUnavailable branchReflogState = iota
	reflogUnchanged
	reflogAdvanced
)

// inspectBranchReflog distinguishes a branch that never moved past creation
// (including across renames) from one whose reflog records actual commits or
// history updates, and from an unavailable/disabled reflog.
func inspectBranchReflog(ctx context.Context, repoGit *git.Git, branch, headOID string) branchReflogState {
	out, err := repoGit.RunWithContext(ctx, "log", "-g", "--format=%H\t%gs", "refs/heads/"+branch)
	if err != nil {
		return reflogUnavailable
	}
	count := 0
	allCreationOrRenameAtHead := true
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		count++
		oid, msg, ok := strings.Cut(line, "\t")
		if !ok {
			allCreationOrRenameAtHead = false
			continue
		}
		if strings.TrimSpace(oid) != headOID {
			allCreationOrRenameAtHead = false
			break
		}
		msg = strings.TrimSpace(msg)
		if !strings.HasPrefix(msg, "branch: Created") && !strings.HasPrefix(msg, "Branch: renamed") {
			allCreationOrRenameAtHead = false
			break
		}
	}
	if count == 0 {
		return reflogUnavailable
	}
	if allCreationOrRenameAtHead {
		return reflogUnchanged
	}
	return reflogAdvanced
}

func isOnFirstParentChain(ctx context.Context, repoGit *git.Git, headOID, baseOID string) (bool, error) {
	if headOID == baseOID {
		return true, nil
	}
	out, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-list", "--first-parent", baseOID, "^"+headOID+"^@")
	if err != nil {
		out, err = repoGit.RunWithContext(ctx, "--no-replace-objects", "rev-list", "--first-parent", baseOID)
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

func resolveCommonDir(ctx context.Context, repoGit *git.Git) (string, error) {
	commonDirOut, err := repoGit.RunWithContext(ctx, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir := strings.TrimSpace(commonDirOut)
	if commonDir == "" {
		return "", errors.New("empty git common dir")
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repoGit.WorkDir(), commonDir)
	}
	return filepath.Clean(commonDir), nil
}

func gitConfigIsUnset(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

// hasCustomMergeConfig fails closed if effective Git config sets merge.default,
// merge.renormalize, or attr.tree, which can cause merge-tree to discard or
// normalize away real branch edits.
func hasCustomMergeConfig(ctx context.Context, repoGit *git.Git) bool {
	if out, err := repoGit.RunWithContext(ctx, "config", "--get-all", "merge.default"); err == nil {
		for line := range strings.SplitSeq(out, "\n") {
			if strings.TrimSpace(line) != "" {
				return true
			}
		}
	} else if !gitConfigIsUnset(err) {
		return true
	}
	if out, err := repoGit.RunWithContext(ctx, "config", "--get-all", "--bool", "merge.renormalize"); err == nil {
		for line := range strings.SplitSeq(out, "\n") {
			if strings.TrimSpace(line) == "true" {
				return true
			}
		}
	} else if !gitConfigIsUnset(err) {
		return true
	}
	if out, err := repoGit.RunWithContext(ctx, "config", "--get-all", "attr.tree"); err == nil {
		for line := range strings.SplitSeq(out, "\n") {
			if strings.TrimSpace(line) != "" {
				return true
			}
		}
	} else if !gitConfigIsUnset(err) {
		return true
	}
	return false
}

// hasCustomMergeAttribute reports whether any merge-relevant attributes file
// (any .gitattributes in baseOID, headOID, or their merge bases, or
// $GIT_COMMON_DIR/info/attributes) configures a `merge` attribute rule.
// Fails closed (returns true) on read or Git errors so Stage 2 never trusts
// `git merge-tree` when custom merge behavior cannot be ruled out.
func hasCustomMergeAttribute(ctx context.Context, repoGit *git.Git, commonDir, baseOID, headOID, mergeBase string) bool {
	infoAttrs := filepath.Join(commonDir, "info", "attributes")
	if data, err := os.ReadFile(infoAttrs); err == nil {
		if attributesHaveMergeRule(string(data)) {
			return true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return true
	}

	commits := []string{baseOID, headOID}
	if allMB, mbErr := repoGit.RunWithContext(ctx, "--no-replace-objects", "merge-base", "--all", baseOID, headOID); mbErr == nil {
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

		treeOut, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "ls-tree", "-r", "-z", "--full-name", commit)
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
			content, err := repoGit.RunWithContext(ctx, "--no-replace-objects", "cat-file", "blob", blobOID)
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
