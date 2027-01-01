// Package cleanup clears idle worktree build outputs, guards the shared Go
// build cache, and runs opt-in timer-based build-output cleanup.
package cleanup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/fslink"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

// BuildOutputTarget represents one configured build output folder inside a worktree.
type BuildOutputTarget struct {
	WorktreePath   string `json:"worktree_path"`
	RepositoryRoot string `json:"repository_root"`
	Branch         string `json:"branch,omitempty"`
	RelativePath   string `json:"relative_path"`
	SizeBytes      int64  `json:"size_bytes"`
	IdleSeconds    int64  `json:"idle_seconds"`
	Action         string `json:"action"` // "would_clean", "cleaned", "skipped", "failed"
	Reason         string `json:"reason,omitempty"`
	Error          string `json:"error,omitempty"`
}

// BuildOutputCandidate describes one worktree eligible for build-output inspection.
type BuildOutputCandidate struct {
	WorktreePath   string
	RepositoryRoot string
	Branch         string
	Generation     string
	ExpectedGitDir string
	CreatedAt      time.Time
	SessionLive    bool
	Locked         bool
	BuildOutputs   []string
}

// BuildOutputOptions controls CleanBuildOutputs execution.
type BuildOutputOptions struct {
	IdleThreshold     time.Duration
	KeepWarm          int
	DryRun            bool
	Now               func() time.Time
	CheckProcesses    func(context.Context, string) error
	CheckCore         func(context.Context, *models.Config, string, string) error
	CheckSession      func(context.Context, BuildOutputCandidate) (bool, error)
	CheckBeforeDelete func(context.Context, BuildOutputCandidate) (string, error)
	// GuardDelete optionally acquires a per-worktree guard (such as a registry
	// creation lease plus cleanliness verification) held across revalidation
	// and deletion. Returning a non-empty skipReason skips the target cleanly.
	GuardDelete func(context.Context, BuildOutputCandidate) (release func(), skipReason string, err error)
	// OnCleaned is called immediately after each directory is deleted. A
	// non-nil error halts the remainder of the sweep and is returned to the caller.
	OnCleaned func(BuildOutputTarget) error
	Config    *models.Config
}

// CleanBuildOutputs inspects configured build_output directories across
// candidates and deletes only ignored, untracked, non-symlink directories in
// idle, inactive worktrees. Every path component is opened without following
// symlinks or crossing intervening Git repository boundaries, tracked-file
// checks are case-aware, and registration/lock/activity guards are revalidated
// immediately before deletion.
func CleanBuildOutputs(
	ctx context.Context,
	candidates []BuildOutputCandidate,
	opts BuildOutputOptions,
) ([]BuildOutputTarget, int64, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	checkProcs := opts.CheckProcesses
	if checkProcs == nil {
		checkProcs = lifecycle.CheckWorktreeProcesses
	}
	checkCore := opts.CheckCore
	if checkCore == nil {
		checkCore = func(ctx context.Context, cfg *models.Config, wtPath, gen string) error {
			if cfg == nil {
				return nil
			}
			_, err := lifecycle.PrepareCoreWorkspaceRemoval(ctx, cfg, wtPath, gen)
			return err
		}
	}
	protectedNames := credentials.ProtectedNames(opts.Config)
	procSnap := lifecycle.SnapshotProcessCWDs(ctx)

	type candidateInfo struct {
		cand      BuildOutputCandidate
		hasOutput bool
	}
	repoGroups := make(map[string][]candidateInfo)
	repoHasOutput := make(map[string]bool)
	for _, cand := range candidates {
		if len(cand.BuildOutputs) == 0 {
			continue
		}
		repoKey := utils.PathKey(cand.RepositoryRoot)
		hasOut := hasAnyExistingBuildOutput(cand)
		if hasOut {
			repoHasOutput[repoKey] = true
		}
		repoGroups[repoKey] = append(repoGroups[repoKey], candidateInfo{cand: cand, hasOutput: hasOut})
	}

	type measured struct {
		cand      BuildOutputCandidate
		usage     lifecycle.WorktreeUsage
		hasOutput bool
	}
	byRepo := make(map[string][]measured)
	for repoKey, group := range repoGroups {
		if !repoHasOutput[repoKey] {
			continue
		}
		for _, info := range group {
			if !info.hasOutput && opts.KeepWarm <= 0 {
				continue
			}
			usage, err := lifecycle.MeasureWorktreeUsage(ctx, info.cand.WorktreePath, info.cand.CreatedAt, info.cand.SessionLive, procSnap, now)
			if err != nil {
				continue
			}
			byRepo[repoKey] = append(byRepo[repoKey], measured{cand: info.cand, usage: usage, hasOutput: info.hasOutput})
		}
	}

	// Sibling warmth rule: mark the KeepWarm most recently active worktrees
	// per repository so they stay warm while older siblings can be cleared.
	warmPaths := make(map[string]bool)
	if opts.KeepWarm > 0 {
		for _, group := range byRepo {
			slices.SortFunc(group, func(a, b measured) int {
				if a.usage.LastActivity.After(b.usage.LastActivity) {
					return -1
				}
				if a.usage.LastActivity.Before(b.usage.LastActivity) {
					return 1
				}
				return strings.Compare(utils.PathKey(a.cand.WorktreePath), utils.PathKey(b.cand.WorktreePath))
			})
			for i := 0; i < len(group) && i < opts.KeepWarm; i++ {
				warmPaths[utils.PathKey(group[i].cand.WorktreePath)] = true
			}
		}
	}

	var results []BuildOutputTarget
	var totalReclaimed int64

	var flat []measured
	for _, group := range byRepo {
		flat = append(flat, group...)
	}
	slices.SortFunc(flat, func(a, b measured) int {
		return strings.Compare(utils.PathKey(a.cand.WorktreePath), utils.PathKey(b.cand.WorktreePath))
	})

	for _, item := range flat {
		if err := ctx.Err(); err != nil {
			return results, totalReclaimed, err
		}
		if !item.hasOutput {
			continue
		}
		cand := item.cand
		usage := item.usage
		idleSecs := int64(usage.Idle / time.Second)

		skipReason := worktreeSkipReason(ctx, cand, usage, warmPaths[utils.PathKey(cand.WorktreePath)], opts.IdleThreshold, checkProcs, checkCore, opts.CheckSession, opts.Config)

		wtRoot, openErr := fslink.OpenRoot(cand.WorktreePath)
		if openErr != nil {
			continue
		}
		wtGit := git.NewForInventory(ctx, cand.WorktreePath, protectedNames)

		var sweepAbortErr error
		for _, rawRel := range cand.BuildOutputs {
			if sweepAbortErr != nil {
				break
			}
			rel := normalizeBuildOutputRel(rawRel)
			if rel == "" {
				results = append(results, BuildOutputTarget{
					WorktreePath:   cand.WorktreePath,
					RepositoryRoot: cand.RepositoryRoot,
					Branch:         cand.Branch,
					RelativePath:   rawRel,
					IdleSeconds:    idleSecs,
					Action:         "skipped",
					Reason:         "invalid_path",
				})
				continue
			}

			// Walk parent components strictly with OpenRootNoFollow so
			// intermediate symlinks or nested .git repository boundaries can
			// never redirect deletion into another repository or outside root.
			parentRoot, baseName, actualRel, resolveReason, resolveErr := openVerifiedParent(wtRoot, rel)
			if resolveReason == "not_exist" {
				continue
			}
			if resolveReason != "" {
				errMsg := ""
				if resolveErr != nil {
					errMsg = resolveErr.Error()
				}
				results = append(results, BuildOutputTarget{
					WorktreePath:   cand.WorktreePath,
					RepositoryRoot: cand.RepositoryRoot,
					Branch:         cand.Branch,
					RelativePath:   rel,
					IdleSeconds:    idleSecs,
					Action:         "skipped",
					Reason:         resolveReason,
					Error:          errMsg,
				})
				continue
			}

			func() {
				defer func() {
					if parentRoot != wtRoot {
						_ = parentRoot.Close()
					}
				}()

				info, statErr := parentRoot.Lstat(baseName)
				if errors.Is(statErr, os.ErrNotExist) {
					return
				}
				if statErr != nil {
					results = append(results, BuildOutputTarget{
						WorktreePath:   cand.WorktreePath,
						RepositoryRoot: cand.RepositoryRoot,
						Branch:         cand.Branch,
						RelativePath:   actualRel,
						IdleSeconds:    idleSecs,
						Action:         "skipped",
						Reason:         "unreadable",
						Error:          statErr.Error(),
					})
					return
				}
				if info.Mode()&os.ModeSymlink != 0 {
					results = append(results, BuildOutputTarget{
						WorktreePath:   cand.WorktreePath,
						RepositoryRoot: cand.RepositoryRoot,
						Branch:         cand.Branch,
						RelativePath:   actualRel,
						IdleSeconds:    idleSecs,
						Action:         "skipped",
						Reason:         "symlink",
					})
					return
				}
				if !info.IsDir() {
					results = append(results, BuildOutputTarget{
						WorktreePath:   cand.WorktreePath,
						RepositoryRoot: cand.RepositoryRoot,
						Branch:         cand.Branch,
						RelativePath:   actualRel,
						IdleSeconds:    idleSecs,
						Action:         "skipped",
						Reason:         "not_directory",
					})
					return
				}

				absDir := filepath.Join(cand.WorktreePath, filepath.FromSlash(actualRel))
				sizeBytes, _, _ := lifecycle.MeasureDirSize(ctx, absDir)

				target := BuildOutputTarget{
					WorktreePath:   cand.WorktreePath,
					RepositoryRoot: cand.RepositoryRoot,
					Branch:         cand.Branch,
					RelativePath:   actualRel,
					SizeBytes:      sizeBytes,
					IdleSeconds:    idleSecs,
				}

				if skipReason != "" {
					target.Action = "skipped"
					target.Reason = skipReason
					results = append(results, target)
					return
				}

				if opts.DryRun {
					if reason := verifyCheckoutGitDir(ctx, wtGit, cand.WorktreePath, cand.ExpectedGitDir); reason != "" {
						target.Action = "skipped"
						target.Reason = reason
						results = append(results, target)
						return
					}
					if opts.CheckBeforeDelete != nil {
						if reason, checkErr := opts.CheckBeforeDelete(ctx, cand); reason != "" {
							target.Action = "skipped"
							target.Reason = reason
							if checkErr != nil {
								target.Error = checkErr.Error()
							}
							results = append(results, target)
							return
						}
					}
					// Verify Git ignores the folder, tracks zero files in it
					// (case-aware for macOS/Windows), and no nested repo lives inside.
					if reason := verifySafeBuildOutputDir(ctx, wtGit, cand.WorktreePath, parentRoot, baseName, actualRel); reason != "" {
						target.Action = "skipped"
						target.Reason = reason
						results = append(results, target)
						return
					}
					target.Action = "would_clean"
					totalReclaimed += sizeBytes
					results = append(results, target)
					return
				}

				// Acquire any caller-supplied per-worktree deletion guard (e.g.,
				// creation lease) so it remains held across revalidation and RemoveAll.
				if opts.GuardDelete != nil {
					release, reason, guardErr := opts.GuardDelete(ctx, cand)
					if release != nil {
						defer release()
					}
					if reason != "" || guardErr != nil {
						target.Action = "skipped"
						if reason != "" {
							target.Reason = reason
						} else {
							target.Reason = "guard_failed"
						}
						if guardErr != nil {
							target.Error = guardErr.Error()
						}
						results = append(results, target)
						return
					}
				}

				// Revalidate worktree identity, backlink ownership, lock state,
				// live sessions, Core workspace, and live processes.
				if reason, revalErr := revalidateWorktreeBeforeClean(ctx, cand, protectedNames, checkProcs, checkCore, opts.CheckSession, opts.Config); reason != "" {
					target.Action = "skipped"
					target.Reason = reason
					if revalErr != nil {
						target.Error = revalErr.Error()
					}
					results = append(results, target)
					return
				}

				// Verify the target entry on the anchored parent handle is still
				// the exact same non-symlink directory, run Git ignore / tracked
				// / nested-repo verification, re-check caller preconditions and
				// target freshness, then re-verify identity right before RemoveAll.
				reInfo, reErr := parentRoot.Lstat(baseName)
				if errors.Is(reErr, os.ErrNotExist) {
					return
				}
				if reErr != nil || reInfo.Mode()&os.ModeSymlink != 0 || !reInfo.IsDir() || !os.SameFile(info, reInfo) {
					target.Action = "skipped"
					target.Reason = "changed_before_delete"
					results = append(results, target)
					return
				}
				if reason := verifySafeBuildOutputDir(ctx, wtGit, cand.WorktreePath, parentRoot, baseName, actualRel); reason != "" {
					target.Action = "skipped"
					target.Reason = reason
					results = append(results, target)
					return
				}
				if opts.CheckBeforeDelete != nil {
					if reason, checkErr := opts.CheckBeforeDelete(ctx, cand); reason != "" {
						target.Action = "skipped"
						target.Reason = reason
						if checkErr != nil {
							target.Error = checkErr.Error()
						}
						results = append(results, target)
						return
					}
				}
				finalInfo, finalErr := parentRoot.Lstat(baseName)
				if errors.Is(finalErr, os.ErrNotExist) {
					return
				}
				if finalErr != nil || finalInfo.Mode()&os.ModeSymlink != 0 || !finalInfo.IsDir() || !os.SameFile(info, finalInfo) {
					target.Action = "skipped"
					target.Reason = "changed_before_delete"
					results = append(results, target)
					return
				}
				if opts.IdleThreshold > 0 && nowFn().Sub(finalInfo.ModTime()) < opts.IdleThreshold {
					target.Action = "skipped"
					target.Reason = "recently_active"
					results = append(results, target)
					return
				}

				if err := parentRoot.RemoveAll(baseName); err != nil {
					target.Action = "failed"
					target.Reason = "remove_failed"
					target.Error = err.Error()
					results = append(results, target)
					return
				}
				target.Action = "cleaned"
				totalReclaimed += sizeBytes
				results = append(results, target)
				if opts.OnCleaned != nil {
					if cbErr := opts.OnCleaned(target); cbErr != nil {
						sweepAbortErr = cbErr
					}
				}
			}()
		}
		_ = wtRoot.Close()
		if sweepAbortErr != nil {
			return results, totalReclaimed, sweepAbortErr
		}
	}
	return results, totalReclaimed, nil
}

// openVerifiedParent walks every directory component of rel from wtRoot using
// fslink.OpenRootNoFollow, refusing intermediate symlinks and intervening .git
// repository boundaries, and resolving the actual on-disk spelling of each
// component so case-insensitive filesystems cannot disguise a tracked folder.
func openVerifiedParent(wtRoot *os.Root, rel string) (parent *os.Root, baseName, actualRel, skipReason string, err error) {
	parts := strings.Split(rel, "/")
	cur := wtRoot
	var resolvedParts []string

	closeOwned := func() {
		if cur != wtRoot && cur != nil {
			_ = cur.Close()
		}
	}

	for i, part := range parts {
		onDiskName, found, readErr := resolveOnDiskEntryName(cur, part)
		if readErr != nil {
			closeOwned()
			return nil, "", "", "unreadable", readErr
		}
		if !found {
			closeOwned()
			return nil, "", "", "not_exist", nil
		}
		resolvedParts = append(resolvedParts, onDiskName)

		if i == len(parts)-1 {
			return cur, onDiskName, strings.Join(resolvedParts, "/"), "", nil
		}

		// Intermediate directory: open strictly without following symlinks and
		// refuse any intervening Git repository boundary (.git inside parent).
		next, openErr := fslink.OpenRootNoFollow(cur, onDiskName)
		if errors.Is(openErr, fslink.ErrIsLink) {
			closeOwned()
			return nil, "", "", "symlink", nil
		}
		if errors.Is(openErr, os.ErrNotExist) {
			closeOwned()
			return nil, "", "", "not_exist", nil
		}
		if openErr != nil {
			closeOwned()
			return nil, "", "", "unreadable", openErr
		}
		closeOwned()
		cur = next

		// If this intermediate directory holds its own .git entry or is a bare
		// Git repository, we would be crossing into a nested repository whose
		// tracked files or Git database the outer repo does not know about.
		if _, gitErr := cur.Lstat(".git"); gitErr == nil {
			closeOwned()
			return nil, "", "", "nested_git_repo", nil
		} else if !errors.Is(gitErr, os.ErrNotExist) {
			closeOwned()
			return nil, "", "", "unreadable", gitErr
		}
		if isBareGitRepoRoot(cur) {
			closeOwned()
			return nil, "", "", "nested_git_repo", nil
		}
	}
	closeOwned()
	return nil, "", "", "invalid_path", nil
}

// resolveOnDiskEntryName reads the directory entries of dir and returns the
// exact on-disk name matching target. A case-folded match is accepted ONLY when
// the underlying filesystem itself treats target and the on-disk entry as the
// same file (e.g. case-insensitive APFS/NTFS), preventing wrong-case matches on
// case-sensitive filesystems.
func resolveOnDiskEntryName(dir *os.Root, target string) (string, bool, error) {
	f, err := dir.Open(".")
	if err != nil {
		return "", false, err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return "", false, readErr
	}
	foldedMatch := ""
	for _, entry := range entries {
		name := entry.Name()
		if name == target {
			return name, true, nil
		}
		if foldedMatch == "" && strings.EqualFold(name, target) {
			foldedMatch = name
		}
	}
	if foldedMatch != "" {
		targetInfo, tErr := dir.Lstat(target)
		foldedInfo, fErr := dir.Lstat(foldedMatch)
		if tErr == nil && fErr == nil && os.SameFile(targetInfo, foldedInfo) {
			return foldedMatch, true, nil
		}
	}
	return "", false, nil
}

func worktreeSkipReason(
	ctx context.Context,
	cand BuildOutputCandidate,
	usage lifecycle.WorktreeUsage,
	isKeptWarm bool,
	idleThreshold time.Duration,
	checkProcs func(context.Context, string) error,
	checkCore func(context.Context, *models.Config, string, string) error,
	checkSession func(context.Context, BuildOutputCandidate) (bool, error),
	cfg *models.Config,
) string {
	if cand.Locked {
		return "locked_worktree"
	}
	if cand.SessionLive {
		return "session_live"
	}
	if checkSession != nil {
		live, err := checkSession(ctx, cand)
		if err != nil || live {
			return "session_live"
		}
	}
	if err := checkCore(ctx, cfg, cand.WorktreePath, cand.Generation); err != nil {
		return "core_workspace_live"
	}
	if err := checkProcs(ctx, cand.WorktreePath); err != nil {
		return "process_live"
	}
	if isKeptWarm {
		return "kept_warm"
	}
	if idleThreshold > 0 && usage.Idle < idleThreshold {
		return "not_idle"
	}
	return ""
}

func revalidateWorktreeBeforeClean(
	ctx context.Context,
	cand BuildOutputCandidate,
	protectedNames []string,
	checkProcs func(context.Context, string) error,
	checkCore func(context.Context, *models.Config, string, string) error,
	checkSession func(context.Context, BuildOutputCandidate) (bool, error),
	cfg *models.Config,
) (string, error) {
	if cand.RepositoryRoot != "" {
		repoGit := git.NewForInventory(ctx, cand.RepositoryRoot, protectedNames)
		wtRepo, err := repoGit.WorktreeRepository(ctx, nil)
		if err != nil {
			return "worktree_changed", err
		}
		inv, err := wtRepo.Inspect(ctx)
		if err != nil {
			return "worktree_changed", err
		}
		matches := 0
		var matchedGitDir string
		for _, e := range inv.Entries {
			if utils.PathKey(e.Path) != utils.PathKey(cand.WorktreePath) {
				continue
			}
			matches++
			if e.Unreadable || !e.Exists || e.StaleGitDir != "" {
				return "worktree_changed", nil
			}
			if e.Locked {
				return "locked_worktree", nil
			}
			if cand.Generation != "" && e.Generation != cand.Generation {
				return "generation_changed", nil
			}
			if cand.ExpectedGitDir != "" && utils.PathKey(e.GitDir) != utils.PathKey(cand.ExpectedGitDir) {
				return "worktree_changed", nil
			}
			matchedGitDir = e.GitDir
		}
		if matches != 1 || matchedGitDir == "" {
			return "worktree_changed", nil
		}
		wtGit := git.NewForInventory(ctx, cand.WorktreePath, protectedNames)
		if reason := verifyCheckoutGitDir(ctx, wtGit, cand.WorktreePath, matchedGitDir); reason != "" {
			return reason, nil
		}
	}
	if checkSession != nil {
		live, err := checkSession(ctx, cand)
		if err != nil {
			return "session_indeterminate", err
		}
		if live {
			return "session_live", nil
		}
	}
	if err := checkCore(ctx, cfg, cand.WorktreePath, cand.Generation); err != nil {
		return "core_workspace_live", err
	}
	if err := checkProcs(ctx, cand.WorktreePath); err != nil {
		return "process_live", err
	}
	return "", nil
}

// verifyCheckoutGitDir ensures the checkout's own .git backlink resolves to
// both worktreePath as its toplevel and expectedGitDir (when known) as its
// exact Git directory, preventing a checkout whose .git points at a sibling
// registration from consulting the wrong Git index.
func verifyCheckoutGitDir(ctx context.Context, wtGit *git.Git, worktreePath, expectedGitDir string) string {
	topOut, topErr := wtGit.RunWithContext(ctx, "rev-parse", "--show-toplevel")
	if topErr != nil || utils.PathKey(strings.TrimSpace(topOut)) != utils.PathKey(worktreePath) {
		return "worktree_changed"
	}
	if expectedGitDir != "" {
		gitDirOut, gdErr := wtGit.RunWithContext(ctx, "rev-parse", "--absolute-git-dir")
		if gdErr != nil || utils.PathKey(strings.TrimSpace(gitDirOut)) != utils.PathKey(expectedGitDir) {
			return "worktree_changed"
		}
	}
	return ""
}

// verifySafeBuildOutputDir ensures actualRel belongs to worktreePath, is
// explicitly ignored by Git, contains zero Git-tracked files (case-insensitively
// checked so core.ignoreCase=true cannot hide tracked files under another case),
// and contains no nested .git entries or unreadable subtrees (failing closed).
func verifySafeBuildOutputDir(
	ctx context.Context,
	wtGit *git.Git,
	worktreePath string,
	parentRoot *os.Root,
	baseName string,
	actualRel string,
) string {
	// 0. Verify Git resolves this worktree to the expected checkout root.
	topOut, topErr := wtGit.RunWithContext(ctx, "rev-parse", "--show-toplevel")
	if topErr != nil || utils.PathKey(strings.TrimSpace(topOut)) != utils.PathKey(worktreePath) {
		return "worktree_changed"
	}
	// 1. Folder must be ignored by Git.
	if _, err := wtGit.RunWithContext(ctx, "check-ignore", "-q", "--", actualRel); err != nil {
		return "not_ignored"
	}
	// 2. Folder must contain zero Git-tracked files. Check the full tracked
	// file list case-insensitively so core.ignoreCase=true on macOS/Windows can
	// never hide tracked files under e.g. "docs/" when deleting "DOCS".
	trackedOut, err := wtGit.RunWithContext(ctx, "ls-files", "-z")
	if err != nil {
		return "git_check_failed"
	}
	lowerPrefix := strings.ToLower(actualRel) + "/"
	for tracked := range strings.SplitSeq(trackedOut, "\x00") {
		if tracked == "" {
			continue
		}
		if strings.EqualFold(tracked, actualRel) || strings.HasPrefix(strings.ToLower(tracked), lowerPrefix) {
			return "has_tracked_files"
		}
	}
	// 3. Walk strictly through os.Root (no symlink following) to reject any
	// nested .git repository or unreadable directory (fail closed!).
	targetRoot, err := fslink.OpenRootNoFollow(parentRoot, baseName)
	if errors.Is(err, fslink.ErrIsLink) {
		return "symlink"
	}
	if err != nil {
		return "unreadable"
	}
	defer func() { _ = targetRoot.Close() }()

	if reason := scanRootForNestedGit(ctx, targetRoot, 0); reason != "" {
		return reason
	}
	return ""
}

func scanRootForNestedGit(ctx context.Context, root *os.Root, depth int) string {
	if ctx.Err() != nil {
		return "canceled"
	}
	if depth > 64 {
		return "unreadable"
	}
	if isBareGitRepoRoot(root) {
		return "nested_git_repo"
	}
	f, err := root.Open(".")
	if err != nil {
		return "unreadable"
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return "unreadable"
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" {
			return "nested_git_repo"
		}
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if entry.IsDir() {
			sub, openErr := fslink.OpenRootNoFollow(root, name)
			if errors.Is(openErr, fslink.ErrIsLink) {
				continue
			}
			if openErr != nil {
				return "unreadable"
			}
			reason := scanRootForNestedGit(ctx, sub, depth+1)
			_ = sub.Close()
			if reason != "" {
				return reason
			}
		}
	}
	return ""
}

// isBareGitRepoRoot reports whether root looks like a bare Git repository
// (regular file HEAD plus objects/ and refs/ directories).
func isBareGitRepoRoot(root *os.Root) bool {
	headInfo, err := root.Lstat("HEAD")
	if err != nil || headInfo.Mode()&os.ModeSymlink != 0 || !headInfo.Mode().IsRegular() {
		return false
	}
	objInfo, err := root.Lstat("objects")
	if err != nil || objInfo.Mode()&os.ModeSymlink != 0 || !objInfo.IsDir() {
		return false
	}
	refsInfo, err := root.Lstat("refs")
	if err != nil || refsInfo.Mode()&os.ModeSymlink != 0 || !refsInfo.IsDir() {
		return false
	}
	return true
}

func normalizeBuildOutputRel(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) || filepath.IsAbs(trimmed) {
		return ""
	}
	slashed := strings.TrimRight(filepath.ToSlash(trimmed), "/")
	if slashed == "" || strings.HasPrefix(slashed, "/") {
		return ""
	}
	if !filepath.IsLocal(filepath.FromSlash(slashed)) {
		return ""
	}
	for part := range strings.SplitSeq(slashed, "/") {
		if part == "" || part == "." || part == ".." || part == ".git" {
			return ""
		}
	}
	return slashed
}

// MatchBuildOutputConfig resolves the configured build_output directories for
// repoRoot from RepositorySettings.
func MatchBuildOutputConfig(cfg *models.Config, repoRoot string) []string {
	if cfg == nil || repoRoot == "" {
		return nil
	}
	for _, setting := range cfg.RepositorySettings {
		if utils.MatchPath(setting.Repository, repoRoot) {
			return slices.Clone(setting.BuildOutput)
		}
	}
	return nil
}

// hasAnyExistingBuildOutput checks via Lstat whether at least one configured
// build_output entry exists inside cand.WorktreePath (or is an invalid path
// that should still be reported as skipped), so sweeps avoid walking entire
// worktree trees when no output directory is present.
func hasAnyExistingBuildOutput(cand BuildOutputCandidate) bool {
	for _, rawRel := range cand.BuildOutputs {
		rel := normalizeBuildOutputRel(rawRel)
		if rel == "" {
			return true
		}
		_, err := os.Lstat(filepath.Join(cand.WorktreePath, filepath.FromSlash(rel)))
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return true
		}
	}
	return false
}
