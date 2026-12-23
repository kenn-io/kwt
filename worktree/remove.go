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
	Path      string
	Identity  IdentityPolicy
	Authority RemovalAuthority
	// Force accepts losing the worktree's own changes. It never permits deleting
	// another registered worktree inside it, or one that Git marks as locked.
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
	return r.probeCheckouts(ctx, paths)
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
// Force skips ordinary dirty inspection; an explicit RequireClean still applies.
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
	// siblings are never re-probed under the repository lock.
	activeProbes := make(map[string]checkoutProbe, len(probes)+1)
	for k, v := range probes {
		activeProbes[k] = v
	}
	var missingPaths []string
	for _, p := range snap.probePaths() {
		if _, ok := activeProbes[lexicalProbeKey(p)]; !ok {
			missingPaths = append(missingPaths, p)
		}
	}
	missingPaths = append(missingPaths, req.Path)
	freshProbes, err := s.repo.probeCheckoutsFresh(ctx, missingPaths)
	if err != nil {
		return check, err
	}
	for k, v := range freshProbes {
		activeProbes[k] = v
	}
	targetProbe := activeProbes[reqKey]
	if targetProbe.unreadable {
		return check, &BacklinkUnreadableError{
			Path:   req.Path,
			Reason: targetProbe.unreadableReason,
			Err:    targetProbe.unreadableErr,
		}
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
	if req.Conditions != nil {
		if err := s.validateRemovalConditions(ctx, req.Path, entry, *req.Conditions); err != nil {
			return check, err
		}
	}
	if entry.GitDirError != "" {
		return check, &IncompleteInventoryError{Path: req.Path, Err: entry.registrationError}
	}
	isSymlink := statErr == nil && info.Mode()&os.ModeSymlink != 0
	if !isSymlink && lexicalProbeKey(entry.Path) != reqKey {
		if entryInfo, entryErr := os.Lstat(entry.Path); entryErr == nil && entryInfo.Mode()&os.ModeSymlink != 0 {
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
		if check.Disposition == CleanupWorktree {
			if nested := nestedWorktrees(inventory.Entries, activeProbes, req.Path, entry); len(nested) > 0 {
				return check, nestedRemovalError(req.Path, entry, nested)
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
	}
	return check, nil
}

// nestedWorktrees returns the entries other than target that deleting target's
// folder would delete. Git ignores them there, so target can look clean. Force
// does not skip this check: it accepts losing target's own changes, and callers
// also set it without the user naming, or knowing about, the nested worktree.
func nestedWorktrees(entries []Entry, probes map[string]checkoutProbe, path string, target Entry) []Entry {
	targetKey := probeKeyFor(target.Path, probes)
	// Recorded paths can go through symlinks, so compare both spellings.
	roots := []string{targetKey, lexicalProbeKey(target.Path), lexicalProbeKey(path)}
	var nested []Entry
	for _, entry := range entries {
		key := probeKeyFor(entry.Path, probes)
		if key == targetKey || !slices.ContainsFunc(roots, func(root string) bool {
			return keyInside(key, root) || keyInside(lexicalProbeKey(entry.Path), root)
		}) {
			continue
		}
		if !entry.Exists && !entry.Unreadable {
			// The probe can predate the repository lock, so confirm the absence.
			if _, err := os.Lstat(entry.Path); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		nested = append(nested, entry)
	}
	return nested
}

// keyInside reports whether the path key names something below root.
func keyInside(key, root string) bool {
	root = strings.TrimSuffix(root, "/")
	if strings.HasPrefix(key, root+"/") {
		return true
	}
	// macOS volumes usually ignore letter case, but path keys preserve it.
	depth := strings.Count(root, "/") + 1
	parts := strings.Split(key, "/")
	if len(parts) <= depth {
		return false
	}
	ancestor := strings.Join(parts[:depth], "/")
	if !strings.EqualFold(ancestor, root) {
		return false
	}
	ancestorInfo, ancestorErr := os.Stat(ancestor)
	rootInfo, rootErr := os.Stat(root)
	return ancestorErr == nil && rootErr == nil && os.SameFile(ancestorInfo, rootInfo)
}

// nestedRemovalError names every short inner path and its step before the reason
// and the outer path, because the dashboard cuts long lines. It names git worktree
// move because a plain mv leaves Git's registration pointing at the old path. An
// inner path recorded through a symlink stays absolute. It suggests removal only
// for a confirmed worktree of this repository.
func nestedRemovalError(path string, target Entry, nested []Entry) *ConditionError {
	var own, foreign, unconfirmed []string
	for _, entry := range nested {
		inner := filepath.FromSlash(entry.Path)
		if relative, err := filepath.Rel(filepath.FromSlash(target.Path), inner); err == nil && filepath.IsLocal(relative) {
			inner = relative
		}
		inner = "'" + inner + "'"
		switch {
		case entry.StaleGitDir != "":
			foreign = append(foreign, inner)
		case entry.Unreadable || entry.registrationError != nil:
			unconfirmed = append(unconfirmed, inner)
		default:
			own = append(own, inner)
		}
	}
	plural := func(paths []string, one, many string) string {
		if len(paths) == 1 {
			return one
		}
		return many
	}
	var steps []string
	if len(foreign) > 0 {
		steps = append(steps, fmt.Sprintf("move %s out first, as kwt doctor advises", strings.Join(foreign, ", ")))
	}
	if len(unconfirmed) > 0 {
		steps = append(steps, fmt.Sprintf("check %s with kwt doctor first, because %s unconfirmed",
			strings.Join(unconfirmed, ", "), plural(unconfirmed, "its owner is", "their owners are")))
	}
	if len(own) > 0 {
		steps = append(steps, fmt.Sprintf("remove %s first, or move %s with git worktree move", strings.Join(own, ", "), plural(own, "it", "them")))
	}
	var relation string
	switch len(nested) {
	case len(own):
		relation = plural(own, "it is another worktree", "they are other worktrees")
	case len(foreign):
		relation = plural(foreign, "it is another repository's checkout", "they are other repositories' checkouts")
	case len(unconfirmed):
		relation = plural(unconfirmed, "it is", "they are")
	default:
		if len(foreign) > 0 {
			steps = append(steps, plural(foreign, "another repository owns ", "other repositories own ")+strings.Join(foreign, ", "))
		}
		relation = "they are"
	}
	return &ConditionError{
		Reason: ReasonNestedWorktree, Path: path,
		message: fmt.Sprintf("%s; %s inside %s", strings.Join(steps, "; "), relation, path),
	}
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
	req.Branches = slices.Clone(req.Branches)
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
		check, err := s.removalPreflight(ctx, req, probes)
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

func (s *Scope) removalPreflight(ctx context.Context, req RemovalRequest, probes map[string]checkoutProbe) (RemovalCheck, error) {
	preflightReq := req
	if req.DeferNativePreflight {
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
