package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	managed "go.kenn.io/kit/git/managed"
)

type RemovalAuthority uint8

const (
	ExactRegisteredPath RemovalAuthority = iota
	MatchingIdentity
)

type CleanupDisposition uint8

const (
	CleanupWorktree CleanupDisposition = iota
	PreserveSymlinkTarget
	MissingArtifacts
)

type RemovalRequest struct {
	Path                                                             string
	Identity                                                         IdentityPolicy
	Authority                                                        RemovalAuthority
	Force, IncludeIgnored, DeleteObservedBranch, ForceObservedBranch bool
	// DeferNativePreflight lets Git enforce its ordinary dirty/submodule rules
	// during cleanup, after Claim, instead of before admission. Explicit
	// RequireClean conditions still run before admission; Force is unchanged.
	DeferNativePreflight bool
	Conditions           *RemovalConditions
	Branches             []managed.BranchRemoval
	// Claim wraps repeatable preflight and at-most-once removal. Both closures
	// expire when Claim returns, even if its outer repository scope remains held.
	Claim func(context.Context, func() error, func() (RemovalResult, error)) (bool, error)
}

type RemovalResult struct {
	managed.RemoveWorktreeResult
	Branch      string
	Claimed     bool
	Disposition CleanupDisposition
}

type RemovalCheck struct {
	Dirty       bool
	Disposition CleanupDisposition
	Entry       Entry
}

func (r *Repository) withRemovalLock(ctx context.Context, fn func(*Scope) error) error {
	var aliasProbes map[string]checkoutProbe
	for attempt := range 2 {
		err := r.WithLock(ctx, func(s *Scope) error {
			s.deferAliasProbe = attempt == 0
			s.aliasProbes = aliasProbes
			return fn(s)
		})
		if needed, ok := errors.AsType[*aliasProbeNeededError](err); ok && attempt == 0 {
			probes, probeErr := r.probeCheckouts(ctx, needed.candidates)
			if probeErr != nil {
				return probeErr
			}
			aliasProbes = probes
			continue
		}
		return err
	}
	return nil
}

func (r *Repository) InspectRemoval(ctx context.Context, req RemovalRequest) (check RemovalCheck, err error) {
	err = r.withRemovalLock(ctx, func(s *Scope) error { check, err = s.InspectRemoval(ctx, req); return err })
	return check, err
}

// InspectRemoval reports dirty state separately from identity/structural errors.
// Force skips ordinary dirty inspection; an explicit RequireClean still applies.
func (s *Scope) InspectRemoval(ctx context.Context, req RemovalRequest) (RemovalCheck, error) {
	check := RemovalCheck{Disposition: CleanupWorktree}
	if err := s.check(ctx); err != nil {
		return check, err
	}
	if !filepath.IsAbs(req.Path) || req.Authority > MatchingIdentity || req.DeleteObservedBranch && len(req.Branches) != 0 {
		return check, errors.New("invalid worktree removal request")
	}
	if err := s.rejectCreation(); err != nil {
		return check, err
	}
	if req.Authority == MatchingIdentity {
		if err := req.Identity.validate(); err != nil {
			return check, err
		}
		if req.Identity.FileName == "" || req.Identity.Generate {
			return check, errors.New("removal requires an explicit identity")
		}
	}
	if req.Conditions != nil && (req.Conditions.RepositoryIdentity != "" || req.Conditions.UpstreamRepository != "") && req.Conditions.MatchRepositoryIdentity == nil {
		return check, errors.New("repository identity conditions require a comparison policy")
	}
	info, statErr := os.Lstat(req.Path)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return check, statErr
	}
	inventory, err := s.inspectForPath(ctx, false, req.Path)
	if err != nil {
		return check, err
	}
	found := false
	reqComparableKey := comparableWorktreePath(req.Path)
	for _, entry := range inventory.Entries {
		if entry.pathComparableKey() != reqComparableKey {
			continue
		}
		if found {
			return check, errors.New("multiple worktree registrations match removal path")
		}
		found = true
		check.Entry = entry
	}
	if !found {
		if errors.Is(statErr, os.ErrNotExist) && req.Authority == ExactRegisteredPath && req.Conditions == nil {
			check.Disposition = MissingArtifacts
			return check, nil
		}
		// The identity or generation the caller selected no longer exists, which
		// callers treat as a refreshable conflict rather than an internal error.
		if req.Authority == MatchingIdentity || (req.Conditions != nil && req.Conditions.Generation != "") {
			return check, errors.Join(&ConditionError{Reason: ReasonGenerationChanged, Path: req.Path}, ErrWorktreeNotFound)
		}
		return check, ErrWorktreeNotFound
	}
	entry := check.Entry
	if entry.IsMain {
		return check, &ConditionError{Reason: ReasonMainWorktree, Path: req.Path}
	}
	if entry.Locked {
		return check, lockedRemovalError(req.Path, entry.LockedReason)
	}
	if entry.Unreadable {
		return check, &IncompleteInventoryError{
			Path: req.Path,
			Err:  fmt.Errorf("worktree is unreadable: %s", entry.UnreadableReason),
		}
	}
	if req.Conditions != nil {
		if err := s.validateRemovalConditions(ctx, req.Path, entry, *req.Conditions); err != nil {
			return check, err
		}
	}
	if entry.GitDirError != "" {
		return check, &IncompleteInventoryError{Path: req.Path, Err: entry.registrationError}
	}
	isSymlink := statErr == nil && info.Mode()&os.ModeSymlink != 0
	if !isSymlink && entry.Path != "" {
		if entryInfo, entryStatErr := os.Lstat(entry.Path); entryStatErr == nil && entryInfo.Mode()&os.ModeSymlink != 0 {
			isSymlink = true
		}
	}
	if isSymlink {
		if req.Authority != ExactRegisteredPath {
			return check, errors.New("worktree identity does not authorize a symlink")
		}
		check.Disposition = PreserveSymlinkTarget
	} else if statErr == nil && !info.IsDir() {
		return check, errors.New("worktree path is not a directory")
	}
	if req.Authority == MatchingIdentity {
		value, err := s.readIdentityFromDir(ctx, entry.GitDir, req.Identity.FileName)
		if err != nil || value != req.Identity.Value {
			return check, &ConditionError{Reason: ReasonGenerationChanged, Path: req.Path}
		}
	}
	if entry.Exists {
		// A registration alone does not authorize a directory now owned by
		// another checkout, even when a stale generation file still exists.
		actual, err := s.repo.run(ctx, req.Path, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return check, err
		}
		if pathKey(strings.TrimSpace(string(actual))) != pathKey(entry.GitDir) {
			return check, &ConditionError{Reason: ReasonBacklinkChanged, Path: req.Path}
		}
		if !req.Force || req.Conditions != nil && req.Conditions.RequireClean {
			args := []string{"status", "--porcelain", "--untracked-files=normal"}
			if req.IncludeIgnored || req.Conditions != nil && req.Conditions.IncludeIgnored {
				args = append(args, "--ignored")
			}
			status, err := s.repo.run(ctx, req.Path, args...)
			if err != nil {
				return check, err
			}
			check.Dirty = strings.TrimSpace(string(status)) != ""
		}
	}
	return check, nil
}

func (s *Scope) validateRemovalConditions(ctx context.Context, path string, entry Entry, conditions RemovalConditions) error {
	if conditions.ExpectedGitDir != "" && (pathKey(entry.DotGitTarget) != pathKey(conditions.ExpectedGitDir) || pathKey(entry.GitDir) != pathKey(conditions.ExpectedGitDir)) {
		return &ConditionError{Reason: ReasonBacklinkChanged, Path: path}
	}
	if conditions.Generation != "" && (ValidateWorktreeGeneration(conditions.Generation) != nil || entry.GenerationStatus != GenerationValid || entry.Generation != conditions.Generation) {
		return &ConditionError{Reason: ReasonGenerationChanged, Path: path}
	}
	if conditions.Head != "" && entry.Head != conditions.Head {
		return &ConditionError{Reason: ReasonHeadChanged, Path: path}
	}
	if conditions.Branch != "" && entry.Branch != conditions.Branch {
		return &ConditionError{Reason: ReasonBranchChanged, Path: path}
	}
	if conditions.RepositoryIdentity != "" {
		remote, err := s.repo.run(ctx, path, "remote", "get-url", "origin")
		if err != nil || !conditions.MatchRepositoryIdentity(strings.TrimSpace(string(remote)), conditions.RepositoryIdentity) {
			return &ConditionError{Reason: ReasonRepositoryChanged, Path: path}
		}
	}
	if conditions.UpstreamRepository != "" || conditions.UpstreamBranch != "" {
		remote, err := s.repo.run(ctx, path, "config", "--get", "branch."+entry.Branch+".remote")
		if err != nil {
			return &ConditionError{Reason: ReasonUpstreamRepositoryChanged, Path: path}
		}
		merge, err := s.repo.run(ctx, path, "config", "--get", "branch."+entry.Branch+".merge")
		if err != nil {
			return &ConditionError{Reason: ReasonUpstreamRepositoryChanged, Path: path}
		}
		branch, valid := strings.CutPrefix(strings.TrimSpace(string(merge)), "refs/heads/")
		if !valid || branch == "" {
			return &ConditionError{Reason: ReasonUpstreamRepositoryChanged, Path: path}
		}
		if conditions.UpstreamRepository != "" {
			url, err := s.repo.run(ctx, path, "remote", "get-url", strings.TrimSpace(string(remote)))
			if err != nil || !conditions.MatchRepositoryIdentity(strings.TrimSpace(string(url)), conditions.UpstreamRepository) {
				return &ConditionError{Reason: ReasonUpstreamRepositoryChanged, Path: path}
			}
		}
		if conditions.UpstreamBranch != "" && branch != conditions.UpstreamBranch {
			return &ConditionError{Reason: ReasonUpstreamBranchChanged, Path: path}
		}
	}
	return nil
}

func (r *Repository) Remove(ctx context.Context, req RemovalRequest) (result RemovalResult, err error) {
	err = r.withRemovalLock(ctx, func(s *Scope) error { result, err = s.Remove(ctx, req); return err })
	return result, err
}

func (s *Scope) Remove(ctx context.Context, req RemovalRequest) (result RemovalResult, err error) {
	if req.Conditions != nil {
		copied := *req.Conditions
		req.Conditions = &copied
	}
	req.Branches = slices.Clone(req.Branches)
	check, err := s.removalPreflight(ctx, req)
	result.Disposition = check.Disposition
	result.Branch = check.Entry.Branch
	result.Remaining = managed.RollbackResult{Path: req.Path, Registration: check.Entry.GitDir, Unverified: err != nil}
	for _, branch := range req.Branches {
		result.BranchesRemaining = append(result.BranchesRemaining, branch.Name)
	}
	if req.DeleteObservedBranch && check.Entry.Branch != "" && !check.Entry.Detached {
		result.BranchesRemaining = append(result.BranchesRemaining, check.Entry.Branch)
	}
	if len(result.BranchesRemaining) > 0 {
		result.Remaining.Branch = result.BranchesRemaining[0]
	}
	if err != nil {
		return result, err
	}
	active, invoked := true, false
	defer func() { active = false }()
	preflight := func() error {
		if !active {
			return errors.New("worktree removal claim has expired")
		}
		_, err := s.removalPreflight(ctx, req)
		return err
	}
	remove := func() error {
		if !active || invoked {
			return errors.New("worktree removal may run only once inside its claim")
		}
		invoked = true
		check, err := s.removalPreflight(ctx, req)
		if err != nil {
			result.Remaining.Unverified = true
			return err
		}
		result.Disposition = check.Disposition
		result.Branch = check.Entry.Branch
		if check.Disposition == PreserveSymlinkTarget {
			return nil
		}
		if check.Disposition == MissingArtifacts {
			result.CheckoutRemoved, result.RegistrationRemoved = true, true
			result.Remaining.Path, result.Remaining.Registration = "", ""
			return s.removeRequestedBranches(ctx, req.Branches, &result)
		}
		branch := check.Entry.Branch
		if check.Entry.Detached {
			branch = ""
		}
		branches := req.Branches
		if req.DeleteObservedBranch && branch != "" {
			branches = []managed.BranchRemoval{{Name: branch, ExpectedOID: check.Entry.Head, Force: req.ForceObservedBranch}}
		}
		root, err := s.rootOutside(ctx, req.Path)
		if err != nil {
			return err
		}
		result.RemoveWorktreeResult, err = managed.RemoveWorktreeFromDisk(ctx, managed.RemoveWorktreeOptions{ProjectRoot: root, Path: req.Path, Branch: branch, Force: req.Force, Branches: branches, Runner: s.repo.runner, RunGit: s.repo.runGit})
		if err != nil && result.RegistrationRemoved {
			if !result.CheckoutRemoved {
				return fmt.Errorf("worktree removed, but files remain at %s: %w", req.Path, err)
			}
			if len(result.BranchesRemaining) > 0 {
				return fmt.Errorf("worktree removed but failed to delete branch: %w", err)
			}
		}
		return err
	}
	if req.Claim != nil {
		result.Claimed, err = req.Claim(ctx, preflight, func() (RemovalResult, error) {
			cleanupErr := remove()
			return result, cleanupErr
		})
	} else {
		result.Claimed = true
		err = remove()
	}
	return result, err
}

// rootOutside returns a directory for Git to run from that removing target
// will not delete. Windows refuses to delete a process's working directory,
// and branch cleanup cannot start from a directory that removal deleted.
func (s *Scope) rootOutside(ctx context.Context, target string) (string, error) {
	within := func(path string) bool {
		key, targetKey := pathKey(path), pathKey(target)
		return key == targetKey || strings.HasPrefix(key, strings.TrimSuffix(targetKey, "/")+"/")
	}
	if !within(s.repo.path) {
		return s.repo.path, nil
	}
	primary, err := s.repo.PrimaryPath(ctx)
	if err != nil {
		return "", fmt.Errorf("find a repository directory outside %s: %w", target, err)
	}
	if !within(primary) {
		return primary, nil
	}
	return s.repo.commonDir, nil
}

// removeRequestedBranches applies requested branch cleanup when the checkout
// and its registration were already gone, so Git's removal never ran.
func (s *Scope) removeRequestedBranches(ctx context.Context, branches []managed.BranchRemoval, result *RemovalResult) error {
	for _, branch := range branches {
		absent, err := s.RemoveBranch(ctx, branch)
		if absent {
			result.BranchesRemoved = append(result.BranchesRemoved, branch.Name)
			result.BranchesRemaining = slices.DeleteFunc(result.BranchesRemaining, func(name string) bool { return name == branch.Name })
			result.Remaining.Branch = ""
			if len(result.BranchesRemaining) > 0 {
				result.Remaining.Branch = result.BranchesRemaining[0]
			}
		}
		if err != nil {
			return fmt.Errorf("worktree already removed but failed to delete branch %s: %w", branch.Name, err)
		}
	}
	return nil
}

func (s *Scope) removalPreflight(ctx context.Context, req RemovalRequest) (RemovalCheck, error) {
	preflightReq := req
	if req.DeferNativePreflight {
		preflightReq.Force = true
	}
	check, err := s.InspectRemoval(ctx, preflightReq)
	if err != nil {
		return check, err
	}
	if check.Dirty {
		return check, &ConditionError{Reason: ReasonDirty, Path: req.Path}
	}
	if !req.DeferNativePreflight && !req.Force && check.Entry.Exists && check.Disposition == CleanupWorktree {
		out, err := s.repo.run(ctx, req.Path, "submodule", "status", "--recursive")
		if err != nil {
			return check, fmt.Errorf("inspect worktree submodules: %w", err)
		}
		for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
			if line != "" && line[0] != '-' {
				return check, &ConditionError{Reason: ReasonInitializedSubmodule, Path: req.Path}
			}
		}
	}
	return check, nil
}

func lockedRemovalError(path, reason string) *ConditionError {
	// Git C-quotes lock reasons containing quotes or control characters.
	if strings.HasPrefix(reason, "\"") {
		if decoded, err := strconv.Unquote(reason); err == nil {
			reason = decoded
		}
	}
	detail := "No lock reason was recorded."
	if reason != "" {
		detail = "Git reported: " + reason + "."
	}
	quotedPath := "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
	shell := ""
	if runtime.GOOS == "windows" {
		quotedPath = quotePowerShellPath(path)
		shell = " in PowerShell"
	}
	return &ConditionError{
		Reason: ReasonLocked, Path: path,
		message: fmt.Sprintf("worktree %s is locked by Git. %s Run git worktree unlock %s from its repository%s, then retry deletion.", path, detail, quotedPath, shell),
	}
}

func quotePowerShellPath(path string) string {
	// PowerShell also recognizes typographic single quotes as delimiters.
	return "'" + strings.NewReplacer("'", "''", "‘", "‘‘", "’", "’’", "‚", "‚‚", "‛", "‛‛").Replace(path) + "'"
}
