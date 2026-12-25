package worktree

import "fmt"

// ConditionReason identifies the observation that invalidated cleanup.
type ConditionReason string

const (
	ReasonBacklinkChanged           ConditionReason = "backlink_changed"
	ReasonGenerationChanged         ConditionReason = "generation_changed"
	ReasonHeadChanged               ConditionReason = "head_changed"
	ReasonRepositoryChanged         ConditionReason = "repository_identity_changed"
	ReasonBranchChanged             ConditionReason = "branch_changed"
	ReasonUpstreamRepositoryChanged ConditionReason = "upstream_repository_changed"
	ReasonUpstreamBranchChanged     ConditionReason = "upstream_branch_changed"
	ReasonDirty                     ConditionReason = "dirty_worktree"
	ReasonUnreachableCommit         ConditionReason = "unreachable_commit"
	ReasonInitializedSubmodule      ConditionReason = "initialized_submodule"
	ReasonOperationInProgress       ConditionReason = "operation_in_progress"
	ReasonLocked                    ConditionReason = "locked_worktree"
	ReasonMainWorktree              ConditionReason = "main_worktree"
	ReasonNestedWorktree            ConditionReason = "nested_worktree"
)

type ConditionError struct {
	Reason ConditionReason
	Path   string
	// Commit is the detached commit behind ReasonUnreachableCommit.
	Commit  string
	message string
}

func (e *ConditionError) Error() string {
	if e.message != "" {
		return e.message
	}
	return fmt.Sprintf("worktree %s for %s", e.Reason, e.Path)
}

// RemovalConditions are rechecked immediately before Git cleanup. The caller
// supplies repository identity comparison because application identity rules
// need not match Git clone-URL normalization. Empty fields impose no condition;
// callers that require generation fencing must supply a validated Generation.
// Generation compares kwt's generation marker; select another application's
// marker with RemovalRequest.Identity and MatchingIdentity instead.
// RequireReachableHead refuses a detached worktree whose commit is not in any
// branch, tag, remote-tracking branch, or the latest stash, because removal
// could lose that work.
// RequireNoOperation refuses, even with Force, a worktree with a rebase, merge,
// cherry-pick, revert, or bisect in progress. Set it when the user agreed only to
// lose changed files. Without Force, removal always refuses.
type RemovalConditions struct {
	ExpectedGitDir, Generation, Head, RepositoryIdentity string
	Branch, UpstreamRepository, UpstreamBranch           string
	RequireNoOperation                                   bool
	RequireClean, IncludeIgnored, RequireReachableHead   bool
	MatchRepositoryIdentity                              func(remoteURL, expected string) bool
}
