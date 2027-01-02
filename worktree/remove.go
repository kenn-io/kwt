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

	"go.kenn.io/kit/fslink"
	gitcmd "go.kenn.io/kit/git/cmd"
	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/utils"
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
	Path      string
	Identity  IdentityPolicy
	Authority RemovalAuthority
	// Force accepts losing the worktree's own changes. It never permits deleting
	// another registered worktree inside it, or one that Git marks as locked.
	Force, IncludeIgnored, DeleteObservedBranch, ForceObservedBranch bool
	// Nested names registered worktrees inside Path whose folders go with it. Any
	// other worktree inside Path still refuses the removal, also one that was
	// added, or that took a named one's place, since the user agreed. The branches
	// of nested worktrees stay, and so do their registrations, which Git can then
	// prune.
	Nested []NestedWorktree
	// ProtectHiddenChanges refuses, even with Force, to delete changes that Git
	// status does not report: files marked skip-worktree or assume-unchanged,
	// local files inside an uninitialized submodule, and case-variant untracked
	// files hidden under core.ignorecase=true. Set it when the user agreed to
	// lose only the changes they were shown, which cannot include these. Without
	// Force they always refuse.
	ProtectHiddenChanges bool
	// DeferNativePreflight lets Git enforce its ordinary dirty/submodule rules
	// during cleanup, after Claim, instead of before admission. Explicit
	// RequireClean conditions still run before admission; Force is unchanged.
	DeferNativePreflight bool
	Conditions           *RemovalConditions
	Branches             []managed.BranchRemoval
	// Claim wraps repeatable preflight and at-most-once removal. Both closures
	// expire when Claim returns, even if its outer repository scope remains held.
	Claim func(context.Context, func() error, func() (RemovalResult, error)) (bool, error)
	// Trash, when non-nil, moves the checkout and its administrative gitdir
	// into a same-filesystem trash folder instead of deleting files from disk.
	Trash *TrashOptions
	// keepOperation remembers a missing Force when the native preflight is deferred.
	keepOperation bool
}

// NestedWorktree is a worktree that the user agreed to lose together with the
// one around it. Removal does not check it for changes, a Git lock, or running
// programs, so the caller must do that or ask about it.
type NestedWorktree struct {
	// Path is absolute.
	Path string
	// Identity holds the marker file and its value from when the user was asked.
	// Repository.EnsureIdentity creates a marker for a worktree that has none.
	Identity IdentityPolicy
}

type RemovalResult struct {
	managed.RemoveWorktreeResult
	Branch      string
	Claimed     bool
	Disposition CleanupDisposition
	Trash       *TrashResult
}

type RemovalCheck struct {
	Dirty       bool
	Disposition CleanupDisposition
	Entry       Entry
}

func (r *Repository) preProbeForRemoval(ctx context.Context, reqPath string) (map[string]checkoutProbe, error) {
	var snap inventorySnapshot
	if err := r.WithLock(ctx, func(s *Scope) error {
		var err error
		snap, err = s.snapshotInventory(ctx, false)
		return err
	}); err != nil {
		return nil, err
	}
	paths := append(snap.probePaths(), reqPath)
	probes, err := r.probeCheckouts(ctx, paths)
	if err != nil || probes[lexicalProbeKey(reqPath)].unreadable {
		return probes, err
	}
	return probes, r.locateTimedOutCheckouts(ctx, probes)
}

func (r *Repository) InspectRemoval(ctx context.Context, req RemovalRequest) (check RemovalCheck, err error) {
	if !filepath.IsAbs(req.Path) {
		return RemovalCheck{Disposition: CleanupWorktree}, errors.New("invalid worktree removal request")
	}
	probes, err := r.preProbeForRemoval(ctx, req.Path)
	if err != nil {
		return RemovalCheck{Disposition: CleanupWorktree}, err
	}
	err = r.WithLock(ctx, func(s *Scope) error { check, err = s.inspectRemoval(ctx, req, probes); return err })
	return check, err
}

// InspectRemoval reports dirty state separately from identity/structural errors.
// Hidden changes are an error, because only the error can name the files.
// Force skips ordinary dirty inspection; an explicit RequireClean still applies.
// Without Force, a Git operation in progress is an error.
func (s *Scope) InspectRemoval(ctx context.Context, req RemovalRequest) (RemovalCheck, error) {
	return s.inspectRemoval(ctx, req, nil)
}

func (s *Scope) inspectRemoval(ctx context.Context, req RemovalRequest, probes map[string]checkoutProbe) (RemovalCheck, error) {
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
	for _, nested := range req.Nested {
		if err := nested.Identity.validate(); err != nil {
			return check, err
		}
		if !filepath.IsAbs(nested.Path) || nested.Identity.FileName == "" || nested.Identity.Generate {
			return check, errors.New("a nested worktree requires an absolute path and an explicit identity")
		}
	}
	if req.Conditions != nil && (req.Conditions.RepositoryIdentity != "" || req.Conditions.UpstreamRepository != "") && req.Conditions.MatchRepositoryIdentity == nil {
		return check, errors.New("repository identity conditions require a comparison policy")
	}
	reqKey := lexicalProbeKey(req.Path)
	if preProbe, ok := probes[reqKey]; ok && preProbe.unreadable {
		return check, &BacklinkUnreadableError{
			Path:   req.Path,
			Reason: preProbe.unreadableReason,
			Err:    preProbe.unreadableErr,
		}
	}
	info, statErr := os.Lstat(req.Path)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return check, statErr
	}
	snap, err := s.snapshotInventory(ctx, false)
	if err != nil {
		return check, err
	}
	// Copy or build the probe map; re-probe the removal target fresh when it was
	// readable, while reusing pre-collected probes for sibling entries so stalled
	// siblings are never re-probed under the repository lock. A sibling that was
	// missing is probed again, because its folder can be back by now. With
	// named nested worktrees every readable sibling is, because something else can
	// have taken the place of one.
	activeProbes := make(map[string]checkoutProbe, len(probes)+1)
	for k, v := range probes {
		activeProbes[k] = v
	}
	var freshPaths []string
	for _, p := range snap.probePaths() {
		if probe := activeProbes[lexicalProbeKey(p)]; !probe.unreadable && (!probe.exists || len(req.Nested) > 0) {
			freshPaths = append(freshPaths, p)
		}
	}
	for _, nested := range req.Nested {
		freshPaths = append(freshPaths, nested.Path)
	}
	freshPaths = append(freshPaths, req.Path)
	freshProbes, err := s.repo.probeCheckoutsFresh(ctx, freshPaths)
	if err != nil {
		return check, err
	}
	targetProbe := freshProbes[reqKey]
	if targetProbe.unreadable {
		return check, &BacklinkUnreadableError{
			Path:   req.Path,
			Reason: targetProbe.unreadableReason,
			Err:    targetProbe.unreadableErr,
		}
	}
	if err := s.repo.locateTimedOutCheckouts(ctx, freshProbes); err != nil {
		return check, err
	}
	for k, v := range freshProbes {
		activeProbes[k] = v
	}
	inventory, err := assembleInventory(ctx, s.repo, snap, activeProbes)
	if err != nil {
		return check, err
	}
	targetComparableKey := targetProbe.comparableKey
	if targetComparableKey == "" {
		targetComparableKey = reqKey
	}
	found := false
	for _, entry := range inventory.Entries {
		entryKey := probeKeyFor(entry.Path, activeProbes)
		if entryKey != targetComparableKey {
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
	if entry.Unreadable {
		return check, &BacklinkUnreadableError{
			Path:   entry.Path,
			Reason: entry.UnreadableReason,
		}
	}
	if entry.IsMain {
		return check, &ConditionError{Reason: ReasonMainWorktree, Path: req.Path}
	}
	if entry.Locked {
		return check, lockedRemovalError(req.Path, entry.LockedReason)
	}
	// This comes before the conditions, because a rebase also detaches HEAD and
	// can leave it at a commit that no branch has yet.
	if entry.Exists && entry.GitDirError == "" && (!req.Force || req.keepOperation || req.Conditions != nil && req.Conditions.RequireNoOperation) {
		operation, err := s.repo.operationInProgress(ctx, entry.GitDir)
		if err != nil {
			return check, err
		}
		if operation != "" {
			return check, operationError(req.Path, operation)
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
	isSymlink, symErr := fslink.IsLink(req.Path)
	if symErr != nil && !errors.Is(symErr, os.ErrNotExist) {
		return check, symErr
	}
	if !isSymlink {
		isSymlink, symErr = pathHasSymlinkComponent(entry.Path)
		if symErr != nil {
			return check, symErr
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
		if check.Disposition == CleanupWorktree {
			if err := s.rejectNestedWorktrees(ctx, inventory, activeProbes, req, entry, targetComparableKey); err != nil {
				return check, err
			}
			if req.Conditions != nil && req.Conditions.OtherWorktrees != nil {
				if err := s.rejectOtherWorktrees(ctx, req.Conditions.OtherWorktrees(ctx), req.Path, entry, targetComparableKey); err != nil {
					return check, err
				}
			}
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
		if !check.Dirty && (!req.Force || req.ProtectHiddenChanges || req.Conditions != nil && req.Conditions.RequireClean) {
			dirtySubmodule, err := s.repo.hasNonEmptyUninitializedSubmodule(ctx, req.Path)
			if err != nil {
				return check, err
			}
			if dirtySubmodule {
				return check, &ConditionError{
					Reason:  ReasonHiddenChanges,
					Path:    req.Path,
					message: fmt.Sprintf("worktree %s has files inside an uninitialized submodule that Git does not report", req.Path),
				}
			}
		}
		if !check.Dirty && (!req.Force || req.ProtectHiddenChanges || req.Conditions != nil && req.Conditions.RequireClean) {
			includeIgnored := req.IncludeIgnored || req.Conditions != nil && req.Conditions.IncludeIgnored
			caseDirty, err := s.repo.hasCaseSensitiveUntrackedFiles(ctx, req.Path, includeIgnored)
			if err != nil {
				return check, err
			}
			if caseDirty {
				return check, &ConditionError{
					Reason:  ReasonHiddenChanges,
					Path:    req.Path,
					message: fmt.Sprintf("worktree %s has untracked files whose names differ only in letter case from tracked files", req.Path),
				}
			}
		}
		if !check.Dirty && (!req.Force || req.ProtectHiddenChanges || req.Conditions != nil && req.Conditions.RequireClean) {
			hidden, err := s.repo.hiddenChanges(ctx, req.Path, entry.GitDir)
			if err != nil {
				return check, fmt.Errorf("%w: %w", ErrHiddenChangesUnknown, err)
			}
			if len(hidden) > 0 {
				return check, hiddenChangesError(req.Path, hidden)
			}
		}
	}
	return check, nil
}

// rejectNestedWorktrees refuses a removal that would delete another registered
// worktree inside target's folder. Git ignores them there, so target can look
// clean. Force does not skip this check: it accepts losing target's own changes,
// and callers also set it without the user naming, or knowing about, the nested
// worktree. Only req.Nested does.
func (s *Scope) rejectNestedWorktrees(ctx context.Context, inventory Inventory, probes map[string]checkoutProbe, req RemovalRequest, target Entry, targetKey string) error {
	inside := func(key string) bool {
		return keyInside(key, targetKey) || keyInside(key, lexicalProbeKey(req.Path))
	}
	var nested []Entry
	registered := make(map[string]bool)
	for _, entry := range inventory.Entries {
		if !entry.Exists && !entry.Unreadable {
			continue
		}
		// A key whose lookup stalled is still as written, so it can match only the
		// target's spelling in the request. An unrelated stalled worktree must not
		// block this removal.
		key := probeKeyFor(entry.Path, probes)
		if !inside(key) {
			continue
		}
		registered[key] = true
		if !s.agreedToLose(ctx, req.Nested, entry, key, probes) {
			nested = append(nested, entry)
		}
	}
	// A named worktree can be gone, but a folder that Git no longer lists at its
	// path is something the user was not asked about.
	for _, named := range req.Nested {
		probe, key := probes[lexicalProbeKey(named.Path)], probeKeyFor(named.Path, probes)
		if (probe.exists || probe.unreadable) && inside(key) && !registered[key] {
			nested = append(nested, Entry{Path: named.Path, registrationError: ErrWorktreeNotFound})
		}
	}
	if len(nested) > 0 {
		return nestedRemovalError(req.Path, target, nested)
	}
	return nil
}

// agreedToLose reports whether entry is still a worktree that the user agreed to
// lose. The path alone does not show that: another checkout can be there now.
func (s *Scope) agreedToLose(ctx context.Context, agreed []NestedWorktree, entry Entry, key string, probes map[string]checkoutProbe) bool {
	if entry.Unreadable || entry.registrationError != nil || pathKey(entry.DotGitTarget) != pathKey(entry.GitDir) {
		return false
	}
	return slices.ContainsFunc(agreed, func(nested NestedWorktree) bool {
		if probeKeyFor(nested.Path, probes) != key {
			return false
		}
		value, err := s.readIdentityFromDir(ctx, entry.GitDir, nested.Identity.FileName)
		return err == nil && value == nested.Identity.Value
	})
}

// keyInside reports whether the path key names something below root.
func keyInside(key, root string) bool {
	return strings.HasPrefix(key, strings.TrimSuffix(root, "/")+"/")
}

// nestedRemovalError puts the short inner paths first because the dashboard cuts
// long lines. It names git worktree move because a plain mv leaves Git's
// registration pointing at the old path. An inner path recorded through a
// symlink stays absolute. It suggests removal only when this repository owns
// every inner checkout.
func nestedRemovalError(path string, target Entry, nested []Entry) *ConditionError {
	shown := make([]string, len(nested))
	unowned := false
	for i, entry := range nested {
		inner := filepath.FromSlash(entry.Path)
		if relative, err := filepath.Rel(filepath.FromSlash(target.Path), inner); err == nil && filepath.IsLocal(relative) {
			inner = relative
		}
		shown[i] = "'" + inner + "'"
		unowned = unowned || entry.registrationError != nil || entry.Unreadable
	}
	names := strings.Join(shown, ", ")
	pronoun, relation := "it", "it is another worktree"
	if len(nested) > 1 {
		pronoun, relation = "them", "they are other worktrees"
	}
	message := fmt.Sprintf("remove %s first, or move %s with git worktree move; %s inside %s", names, pronoun, relation, path)
	if unowned {
		message = fmt.Sprintf("check %s with kwt doctor first and delete nothing there, because another repository may own files inside %s", names, path)
	}
	return &ConditionError{Reason: ReasonNestedWorktree, Path: path, message: message}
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
	if conditions.RequireReachableHead && entry.Detached {
		// Other refs do not keep work: applications overwrite their own, and
		// refs such as refs/bisect belong to one worktree.
		refs, err := s.repo.run(ctx, path, "for-each-ref", "--count=1", "--contains", entry.Head,
			"refs/heads", "refs/tags", "refs/remotes", "refs/stash")
		if err != nil {
			return fmt.Errorf("find refs containing %s: %w", entry.Head, err)
		}
		if strings.TrimSpace(string(refs)) == "" {
			return &ConditionError{Reason: ReasonUnreachableCommit, Path: path, Commit: entry.Head}
		}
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
	if !filepath.IsAbs(req.Path) {
		return RemovalResult{Disposition: CleanupWorktree}, errors.New("invalid worktree removal request")
	}
	probes, err := r.preProbeForRemoval(ctx, req.Path)
	if err != nil {
		return RemovalResult{Disposition: CleanupWorktree}, err
	}
	err = r.WithLock(ctx, func(s *Scope) error { result, err = s.removeWithProbes(ctx, req, probes); return err })
	return result, err
}

func (s *Scope) Remove(ctx context.Context, req RemovalRequest) (RemovalResult, error) {
	return s.removeWithProbes(ctx, req, nil)
}

func (s *Scope) removeWithProbes(ctx context.Context, req RemovalRequest, probes map[string]checkoutProbe) (result RemovalResult, err error) {
	if req.Conditions != nil {
		copied := *req.Conditions
		req.Conditions = &copied
	}
	req.Branches, req.Nested = slices.Clone(req.Branches), slices.Clone(req.Nested)
	check, err := s.removalPreflight(ctx, req, probes)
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
		_, err := s.removalPreflight(ctx, req, probes)
		return err
	}
	remove := func() error {
		if !active || invoked {
			return errors.New("worktree removal may run only once inside its claim")
		}
		invoked = true
		finalReq := req
		if req.Trash != nil {
			// Native `git worktree remove` will not run when moving to trash,
			// so enforce dirty/submodule preflight explicitly before moving.
			finalReq.DeferNativePreflight = false
		}
		check, err := s.removalPreflight(ctx, finalReq, probes)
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
		if req.Trash != nil && check.Entry.Exists {
			if _, statErr := os.Lstat(req.Path); statErr == nil {
				return s.trashWorktree(ctx, req, check, branch, branches, &result)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return statErr
			}
		}
		root, err := s.rootOutside(ctx, req.Path)
		if err != nil {
			return err
		}
		result.RemoveWorktreeResult, err = managed.RemoveWorktreeFromDisk(ctx, managed.RemoveWorktreeOptions{ProjectRoot: root, Path: req.Path, Branch: branch, Force: req.Force, Branches: branches, Runner: s.repo.runner, RunGit: s.repo.runRemovalGit})
		if err != nil && result.RegistrationRemoved {
			if !result.CheckoutRemoved {
				if len(result.BranchesRemaining) > 0 {
					name := result.BranchesRemaining[0]
					return fmt.Errorf("worktree removed, but files remain at %s and branch %s was not deleted; to delete it, run git -C %s branch -d %s: %w", req.Path, name, utils.QuoteShellPath(root), utils.QuoteShellPath(name), err)
				}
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

// runRemovalGit makes Git's own dirty check see untracked files when the user
// sets status.showUntrackedFiles=no. The setting is an argument because
// Runner.Config needs Git 2.31 and loses to an inherited "git -c".
func (r *Repository) runRemovalGit(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
	if len(args) > 1 && args[0] == "worktree" && args[1] == "remove" {
		args = slices.Concat([]string{"-c", "status.showUntrackedFiles=all"}, args)
	}
	if r.runGit != nil {
		return r.runGit(ctx, runner, dir, args...)
	}
	stdout, stderr, err := runner.Run(ctx, dir, nil, args...)
	if err != nil {
		// Failed commands keep stderr so removal refusals stay classifiable.
		return append(stdout, stderr...), err
	}
	// A successful status can still warn on stderr, for example when a
	// configured fsmonitor returns no token. Kit now treats any status
	// output as uncommitted work, so those warnings must not be appended.
	return stdout, nil
}

// rootOutside returns a directory for Git to run from that removing target
// will not delete. Windows refuses to delete a process's working directory,
// and branch cleanup cannot start from a directory that removal deleted.
func (s *Scope) rootOutside(ctx context.Context, target string) (string, error) {
	within := func(path string) bool {
		key, targetKey := pathKey(path), pathKey(target)
		return key == targetKey || keyInside(key, targetKey)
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

func (s *Scope) removalPreflight(ctx context.Context, req RemovalRequest, probes map[string]checkoutProbe) (RemovalCheck, error) {
	preflightReq := req
	preflightReq.keepOperation = !req.Force
	if req.DeferNativePreflight {
		// Git's own dirty check cannot see hidden changes.
		preflightReq.ProtectHiddenChanges = req.ProtectHiddenChanges || !req.Force
		preflightReq.Force = true
	}
	check, err := s.inspectRemoval(ctx, preflightReq, probes)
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
		// Git also refuses while a deinitialized submodule's repository remains.
		if info, err := os.Stat(filepath.Join(check.Entry.GitDir, "modules")); err == nil && info.IsDir() {
			return check, &ConditionError{Reason: ReasonInitializedSubmodule, Path: req.Path}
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
	shell := ""
	if runtime.GOOS == "windows" {
		shell = " in PowerShell"
	}
	return &ConditionError{
		Reason: ReasonLocked, Path: path,
		message: fmt.Sprintf("worktree %s is locked by Git. %s Run git worktree unlock %s from its repository%s, then retry deletion.", path, detail, utils.QuoteShellPath(path), shell),
	}
}

// pathHasSymlinkComponent reports whether path or any ancestor directory is a
// symbolic link or Windows junction.
func pathHasSymlinkComponent(path string) (bool, error) {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		return false, fmt.Errorf("path %q must be absolute", path)
	}
	vol := filepath.VolumeName(cleaned)
	rest := strings.TrimPrefix(cleaned, vol)
	rest = strings.TrimLeft(rest, `/\`)
	if rest == "" {
		return false, nil
	}
	cur := vol + string(filepath.Separator)
	for seg := range strings.SplitSeq(filepath.ToSlash(rest), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		isLink, err := fslink.IsLink(cur)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if isLink {
			return true, nil
		}
	}
	return false, nil
}

// hasNonEmptyUninitializedSubmodule detects local files inside an uninitialized
// gitlink directory, which `git status` and `git worktree remove` omit.
// Initialized submodules (those containing a `.git` entry) are left for the
// dedicated ReasonInitializedSubmodule check or Git's own submodule refusal.
func (r *Repository) hasNonEmptyUninitializedSubmodule(ctx context.Context, worktreePath string) (bool, error) {
	out, err := r.run(ctx, worktreePath, "ls-files", "--stage", "-z")
	if err != nil {
		return false, err
	}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		meta, relPath, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasPrefix(meta, "160000 ") {
			continue
		}
		subAbs := filepath.Join(worktreePath, filepath.FromSlash(relPath))
		info, statErr := os.Lstat(subAbs)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return false, statErr
		}
		if !info.IsDir() {
			return true, nil
		}
		if _, gitErr := os.Lstat(filepath.Join(subAbs, ".git")); gitErr == nil {
			continue
		} else if !errors.Is(gitErr, os.ErrNotExist) {
			return false, gitErr
		}
		entries, readErr := os.ReadDir(subAbs)
		if readErr != nil {
			return false, readErr
		}
		if len(entries) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// hasCaseSensitiveUntrackedFiles catches distinct untracked files whose names
// differ only in letter case from tracked files when `core.ignorecase=true` is
// set on a case-sensitive filesystem (for example, untracked `F` next to
// tracked `f`), which `git status` and `git worktree remove` hide.
func (r *Repository) hasCaseSensitiveUntrackedFiles(ctx context.Context, worktreePath string, includeIgnored bool) (bool, error) {
	icOut, err := r.run(ctx, worktreePath, "config", "--get", "--bool", "--default=false", "core.ignorecase")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(icOut)) != "true" {
		return false, nil
	}
	// Always pass --ignored when overriding core.ignorecase=false: flipping
	// ignorecase changes .gitignore matching (including negated rules like
	// !readme.txt), so collect all candidates here and evaluate collisions
	// against the repository's real ignore rules below when ignored files are
	// excluded.
	statusOut, err := r.run(ctx, worktreePath,
		"-c", "core.fsmonitor=",
		"-c", "core.ignorecase=false",
		"status", "--porcelain", "-z", "--untracked-files=all", "--ignored",
	)
	if err != nil {
		return false, err
	}
	var candidates []string
	parts := strings.Split(string(statusOut), "\x00")
	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if len(entry) < 4 {
			continue
		}
		xy := entry[:2]
		if xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C' {
			i++ // skip rename/copy source path
			continue
		}
		if xy == "??" || xy == "!!" {
			candidates = append(candidates, entry[3:])
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	trackedOut, err := r.run(ctx, worktreePath, "ls-files", "-z")
	if err != nil {
		return false, err
	}
	trackedByFold := make(map[string][]string)
	for rel := range strings.SplitSeq(string(trackedOut), "\x00") {
		if rel == "" {
			continue
		}
		key := strings.ToLower(rel)
		trackedByFold[key] = append(trackedByFold[key], rel)
	}
	for _, rel := range candidates {
		matches := trackedByFold[strings.ToLower(rel)]
		if len(matches) == 0 {
			// Ordinary untracked or ignored files with no case-folded tracked
			// match are already handled by Git's own status and removal checks.
			continue
		}
		candInfo, statErr := os.Lstat(filepath.Join(worktreePath, filepath.FromSlash(rel)))
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return false, statErr
		}
		sameAsTracked := false
		for _, trackedRel := range matches {
			trackedInfo, tErr := os.Lstat(filepath.Join(worktreePath, filepath.FromSlash(trackedRel)))
			if tErr == nil && os.SameFile(candInfo, trackedInfo) {
				sameAsTracked = true
				break
			}
		}
		if sameAsTracked {
			continue
		}
		if includeIgnored {
			return true, nil
		}
		_, ignoreErr := r.run(ctx, worktreePath, "check-ignore", "--no-index", "--quiet", "--", rel)
		if ignoreErr == nil {
			continue
		}
		if gitcmd.IsExitCode(ignoreErr, 1) {
			return true, nil
		}
		return false, ignoreErr
	}
	return false, nil
}
