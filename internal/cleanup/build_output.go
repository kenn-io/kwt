// Package cleanup clears idle worktree build outputs and guards the shared Go
// build cache.
package cleanup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kit/fslink"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

// CleanStagingPrefix marks a temporary sibling directory created in the same
// parent while kwt clean re-verifies a folder before deleting it. If the
// process is hard-killed (for example with SIGKILL) after the rename and before
// deletion, that sibling folder stays on disk; the next kwt clean run reports
// it with reason "leftover_staging" and never deletes it.
const CleanStagingPrefix = ".kwt-clean-staging-"

// BuildOutputTarget represents one configured build output folder (or leftover
// staging folder) inside a worktree.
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
	// AfterRename runs in tests immediately after a folder is moved aside to
	// its staging name and before post-rename re-verification runs.
	AfterRename func(context.Context, string) error
	Config      *models.Config
}

// CleanBuildOutputs inspects explicitly configured build_output directories
// across candidates and deletes only ignored, non-symlink directories with no
// paths in HEAD or the Git index, no hidden changes under the folder, and no
// nested repositories or unreadable subtrees. Real runs move each folder aside
// with a single atomic rename inside its own parent, re-verify everything while
// isolated, and either delete the staged folder or rename it back.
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

	type measured struct {
		cand  BuildOutputCandidate
		usage lifecycle.WorktreeUsage
	}
	var results []BuildOutputTarget
	var totalReclaimed int64

	byRepo := make(map[string][]measured)
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return results, totalReclaimed, err
		}
		if len(cand.BuildOutputs) == 0 {
			continue
		}
		usage, err := lifecycle.MeasureWorktreeUsage(ctx, cand.WorktreePath, cand.CreatedAt, cand.SessionLive, procSnap, now)
		if err != nil {
			if ctx.Err() != nil {
				return results, totalReclaimed, ctx.Err()
			}
			results = append(results, BuildOutputTarget{
				WorktreePath:   cand.WorktreePath,
				RepositoryRoot: cand.RepositoryRoot,
				Branch:         cand.Branch,
				RelativePath:   ".",
				Action:         "skipped",
				Reason:         "measurement_failed",
				Error:          err.Error(),
			})
			continue
		}
		repoKey := utils.PathKey(cand.RepositoryRoot)
		byRepo[repoKey] = append(byRepo[repoKey], measured{cand: cand, usage: usage})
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
		cand := item.cand
		usage := item.usage
		idleSecs := int64(usage.Idle / time.Second)
		isKeptWarm := warmPaths[utils.PathKey(cand.WorktreePath)]

		// Refuse any symlink or Windows junction anywhere along the path to the checkout.
		hasSym, symErr := pathHasSymlinkComponent(cand.WorktreePath)
		if symErr != nil {
			results = append(results, BuildOutputTarget{
				WorktreePath:   cand.WorktreePath,
				RepositoryRoot: cand.RepositoryRoot,
				Branch:         cand.Branch,
				RelativePath:   ".",
				IdleSeconds:    idleSecs,
				Action:         "skipped",
				Reason:         "unreadable",
				Error:          symErr.Error(),
			})
			continue
		}
		if hasSym {
			results = append(results, BuildOutputTarget{
				WorktreePath:   cand.WorktreePath,
				RepositoryRoot: cand.RepositoryRoot,
				Branch:         cand.Branch,
				RelativePath:   ".",
				IdleSeconds:    idleSecs,
				Action:         "skipped",
				Reason:         "symlink",
			})
			continue
		}

		wtRoot, openErr := fslink.OpenRoot(cand.WorktreePath)
		if openErr != nil {
			reason := "unreadable"
			if errors.Is(openErr, fslink.ErrIsLink) {
				reason = "symlink"
			}
			results = append(results, BuildOutputTarget{
				WorktreePath:   cand.WorktreePath,
				RepositoryRoot: cand.RepositoryRoot,
				Branch:         cand.Branch,
				RelativePath:   ".",
				IdleSeconds:    idleSecs,
				Action:         "skipped",
				Reason:         reason,
				Error:          openErr.Error(),
			})
			continue
		}

		// Order valid relative paths shallowest-first so ancestors are checked
		// before descendants (avoiding double-counting overlapping previews).
		type configEntry struct {
			raw string
			rel string
		}
		var validEntries []configEntry
		seenNormalized := make(map[string]bool)
		for _, rawRel := range cand.BuildOutputs {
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
			if seenNormalized[rel] {
				continue
			}
			seenNormalized[rel] = true
			validEntries = append(validEntries, configEntry{raw: rawRel, rel: rel})
		}
		slices.SortFunc(validEntries, func(a, b configEntry) int {
			da, db := strings.Count(a.rel, "/"), strings.Count(b.rel, "/")
			if da != db {
				return da - db
			}
			return strings.Compare(a.rel, b.rel)
		})

		// Report any leftover .kwt-clean-staging-* folders from an earlier
		// hard-killed run in every configured parent directory, without deleting them.
		scannedParents := make(map[string]bool)
		for _, entry := range validEntries {
			parentRel := relParentDir(entry.rel)
			if scannedParents[parentRel] {
				continue
			}
			scannedParents[parentRel] = true
			leftovers := findLeftoverStagingDirs(ctx, wtRoot, cand, parentRel, idleSecs)
			results = append(results, leftovers...)
		}

		// Refresh worktree idle measurement before touching this checkout so
		// edits that arrived while earlier checkouts were cleaned are noticed.
		if !opts.DryRun {
			freshNow := nowFn()
			freshSnap := lifecycle.SnapshotProcessCWDs(ctx)
			if freshUsage, uErr := lifecycle.MeasureWorktreeUsage(ctx, cand.WorktreePath, cand.CreatedAt, cand.SessionLive, freshSnap, freshNow); uErr == nil {
				usage = freshUsage
				idleSecs = int64(usage.Idle / time.Second)
			}
		}

		skipReason, skipErr := worktreeSkipReason(ctx, cand, usage, isKeptWarm, opts.IdleThreshold, checkProcs, checkCore, opts.CheckSession, opts.Config)
		wtGit := git.NewForInventory(ctx, cand.WorktreePath, protectedNames)

		var seenResolved []os.FileInfo
		var wouldCleanAncestors []string

		for _, entry := range validEntries {
			if err := ctx.Err(); err != nil {
				_ = wtRoot.Close()
				return results, totalReclaimed, err
			}
			rel := entry.rel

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
				// Deduplicate case-folded aliases on case-insensitive filesystems.
				for _, prev := range seenResolved {
					if os.SameFile(prev, info) {
						return
					}
				}
				seenResolved = append(seenResolved, info)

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
					if skipErr != nil {
						target.Error = skipErr.Error()
					}
					results = append(results, target)
					return
				}

				// Verify HEAD, index, hidden changes, ignore rule, nested repos,
				// readability, and per-folder freshness.
				if reason := verifySafeBuildOutputDir(ctx, wtGit, cand.WorktreePath, cand.ExpectedGitDir, parentRoot, baseName, actualRel, opts.IdleThreshold, nowFn()); reason != "" {
					target.Action = "skipped"
					target.Reason = reason
					results = append(results, target)
					return
				}

				if opts.DryRun {
					target.Action = "would_clean"
					if !isCoveredByAncestor(actualRel, wouldCleanAncestors) {
						totalReclaimed += sizeBytes
						wouldCleanAncestors = append(wouldCleanAncestors, actualRel)
					}
					results = append(results, target)
					return
				}

				// Real run: move aside inside the same parent directory under
				// repository mutation coordination, re-verify everything while
				// isolated, and either delete or move back.
				cleanTargetWithStaging(
					ctx,
					cand,
					protectedNames,
					parentRoot,
					baseName,
					actualRel,
					info,
					opts,
					nowFn,
					checkProcs,
					checkCore,
					&target,
					&totalReclaimed,
				)
				results = append(results, target)
			}()
		}
		_ = wtRoot.Close()
	}
	return results, totalReclaimed, nil
}

// cleanTargetWithStaging executes the rename-aside protocol for one verified
// build output directory: rename baseName -> .kwt-clean-staging-... inside the
// same parent directory, re-verify path ancestry, worktree identity/activity,
// Git HEAD/index/ignore/hidden-changes, nested repos, and freshness while
// isolated, then either delete the staged folder or rename it back.
func cleanTargetWithStaging(
	ctx context.Context,
	cand BuildOutputCandidate,
	protectedNames []string,
	parentRoot *os.Root,
	baseName string,
	actualRel string,
	origInfo os.FileInfo,
	opts BuildOutputOptions,
	nowFn func() time.Time,
	checkProcs func(context.Context, string) error,
	checkCore func(context.Context, *models.Config, string, string) error,
	target *BuildOutputTarget,
	totalReclaimed *int64,
) {
	parentRel := relParentDir(actualRel)
	stagingName, err := makeStagingName(baseName)
	if err != nil {
		target.Action = "failed"
		target.Reason = "staging_failed"
		target.Error = err.Error()
		return
	}

	var approvedForDelete bool
	runCoordinated := func(inspectFn func(context.Context) (shared.Inventory, error)) {
		// 1. Re-verify parent chain and target identity before renaming.
		if reason, pErr := verifyParentChainMatches(cand.WorktreePath, parentRel, parentRoot); reason != "" {
			target.Action = "skipped"
			target.Reason = reason
			if pErr != nil {
				target.Error = pErr.Error()
			}
			return
		}
		preInfo, preErr := parentRoot.Lstat(baseName)
		if errors.Is(preErr, os.ErrNotExist) {
			target.Action = "skipped"
			target.Reason = "changed_before_delete"
			return
		}
		if preErr != nil || preInfo.Mode()&os.ModeSymlink != 0 || !preInfo.IsDir() || !os.SameFile(origInfo, preInfo) {
			target.Action = "skipped"
			target.Reason = "changed_before_delete"
			return
		}
		if reason, rErr := revalidateWorktreeWithInventory(ctx, cand, inspectFn, protectedNames, checkProcs, checkCore, opts.CheckSession, opts.CheckBeforeDelete, opts.Config); reason != "" {
			target.Action = "skipped"
			target.Reason = reason
			if rErr != nil {
				target.Error = rErr.Error()
			}
			return
		}

		// 2. Atomically move aside inside the same parent directory.
		if renameErr := parentRoot.Rename(baseName, stagingName); renameErr != nil {
			target.Action = "failed"
			target.Reason = "rename_failed"
			target.Error = renameErr.Error()
			return
		}

		// Roll back helper: move stagingName back to baseName if any check fails.
		rollback := func(reason string, cause error) {
			if rbErr := parentRoot.Rename(stagingName, baseName); rbErr != nil {
				target.Action = "failed"
				target.Reason = "rollback_failed"
				target.Error = fmt.Sprintf("%s; failed to move %s back to %s: %v", reason, stagingName, baseName, rbErr)
				return
			}
			target.Action = "skipped"
			target.Reason = reason
			if cause != nil {
				target.Error = cause.Error()
			}
		}

		if opts.AfterRename != nil {
			stagingAbs := filepath.Join(cand.WorktreePath, filepath.FromSlash(joinRel(parentRel, stagingName)))
			if hookErr := opts.AfterRename(ctx, stagingAbs); hookErr != nil {
				rollback("changed_during_clean", hookErr)
				return
			}
		}

		// 3. Re-verify EVERYTHING while the folder is isolated under stagingName.
		// Re-open the full chain from cand.WorktreePath to prove parentRoot was
		// not moved outside the checkout or replaced by a symlink before Rename.
		if reason, pErr := verifyParentChainMatches(cand.WorktreePath, parentRel, parentRoot); reason != "" {
			rollback(reason, pErr)
			return
		}
		if reason, rErr := revalidateWorktreeWithInventory(ctx, cand, inspectFn, protectedNames, checkProcs, checkCore, opts.CheckSession, opts.CheckBeforeDelete, opts.Config); reason != "" {
			rollback(reason, rErr)
			return
		}
		wtGit := git.NewForInventory(ctx, cand.WorktreePath, protectedNames)
		if reason := verifyGitBuildOutputSafety(ctx, wtGit, cand.WorktreePath, cand.ExpectedGitDir, actualRel); reason != "" {
			rollback(reason, nil)
			return
		}
		stagedRoot, openErr := fslink.OpenRootNoFollow(parentRoot, stagingName)
		if openErr != nil {
			reason := "unreadable"
			if errors.Is(openErr, fslink.ErrIsLink) {
				reason = "symlink"
			}
			rollback(reason, openErr)
			return
		}
		scanReason, newestMod := scanRootForNestedGitAndFreshness(ctx, stagedRoot, 0)
		_ = stagedRoot.Close()
		if scanReason != "" {
			rollback(scanReason, nil)
			return
		}
		if opts.IdleThreshold > 0 && !newestMod.IsZero() && nowFn().Sub(newestMod) < opts.IdleThreshold {
			rollback("not_idle", nil)
			return
		}

		approvedForDelete = true
	}

	if cand.RepositoryRoot != "" {
		repoGit := git.NewForInventory(ctx, cand.RepositoryRoot, protectedNames)
		wtRepo, repoErr := repoGit.WorktreeRepository(ctx, nil)
		if repoErr != nil {
			target.Action = "skipped"
			target.Reason = "worktree_changed"
			target.Error = repoErr.Error()
			return
		}
		if lockErr := wtRepo.WithLock(ctx, func(s *shared.Scope) error {
			runCoordinated(s.Inspect)
			return nil
		}); lockErr != nil {
			target.Action = "skipped"
			target.Reason = "worktree_changed"
			target.Error = lockErr.Error()
			return
		}
	} else {
		runCoordinated(nil)
	}

	if !approvedForDelete {
		return
	}

	// 4. Delete the verified, isolated staging directory outside the repo lock
	// so large directory unlinks do not stall other kwt commands.
	if err := parentRoot.RemoveAll(stagingName); err != nil {
		target.Action = "failed"
		target.Reason = "remove_failed"
		target.Error = fmt.Sprintf("delete staged folder %s: %v", stagingName, err)
		return
	}
	target.Action = "cleaned"
	*totalReclaimed += target.SizeBytes
}

// verifyParentChainMatches re-opens cand.WorktreePath and parentRel from
// scratch without following symlinks and confirms that parentRoot still refers
// to that exact same directory inside the checkout.
func verifyParentChainMatches(worktreePath, parentRel string, parentRoot *os.Root) (string, error) {
	hasSym, symErr := pathHasSymlinkComponent(worktreePath)
	if symErr != nil {
		return "unreadable", symErr
	}
	if hasSym {
		return "symlink", nil
	}
	freshWT, err := fslink.OpenRoot(worktreePath)
	if err != nil {
		if errors.Is(err, fslink.ErrIsLink) {
			return "symlink", err
		}
		return "changed_before_delete", err
	}
	defer func() { _ = freshWT.Close() }()

	freshParent := freshWT
	if parentRel != "" {
		opened, reason, openErr := openVerifiedDir(freshWT, parentRel)
		if reason != "" {
			if reason == "not_exist" {
				reason = "changed_before_delete"
			}
			return reason, openErr
		}
		freshParent = opened
		defer func() { _ = freshParent.Close() }()
	}
	oldDot, err := parentRoot.Stat(".")
	if err != nil {
		return "changed_before_delete", err
	}
	newDot, err := freshParent.Stat(".")
	if err != nil {
		return "changed_before_delete", err
	}
	if !os.SameFile(oldDot, newDot) {
		return "changed_before_delete", nil
	}
	return "", nil
}

// openVerifiedDir walks every directory component of dirRel from wtRoot using
// fslink.OpenRootNoFollow, refusing symlinks and intervening Git boundaries.
func openVerifiedDir(wtRoot *os.Root, dirRel string) (*os.Root, string, error) {
	parts := strings.Split(dirRel, "/")
	cur := wtRoot
	closeOwned := func() {
		if cur != wtRoot && cur != nil {
			_ = cur.Close()
		}
	}
	for _, part := range parts {
		onDiskName, found, readErr := resolveOnDiskEntryName(cur, part)
		if readErr != nil {
			closeOwned()
			return nil, "unreadable", readErr
		}
		if !found {
			closeOwned()
			return nil, "not_exist", nil
		}
		next, openErr := fslink.OpenRootNoFollow(cur, onDiskName)
		if errors.Is(openErr, fslink.ErrIsLink) {
			closeOwned()
			return nil, "symlink", nil
		}
		if errors.Is(openErr, os.ErrNotExist) {
			closeOwned()
			return nil, "not_exist", nil
		}
		if openErr != nil {
			closeOwned()
			return nil, "unreadable", openErr
		}
		closeOwned()
		cur = next
		if reason, gitErr := checkDirIsNestedGitRepo(cur); reason != "" {
			closeOwned()
			return nil, reason, gitErr
		}
	}
	return cur, "", nil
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

		if reason, gitErr := checkDirIsNestedGitRepo(cur); reason != "" {
			closeOwned()
			return nil, "", "", reason, gitErr
		}
	}
	closeOwned()
	return nil, "", "", "invalid_path", nil
}

// findLeftoverStagingDirs scans parentRel inside wtRoot for any
// .kwt-clean-staging-* entries left behind by an earlier interrupted run and
// reports them without deleting them.
func findLeftoverStagingDirs(
	ctx context.Context,
	wtRoot *os.Root,
	cand BuildOutputCandidate,
	parentRel string,
	idleSecs int64,
) []BuildOutputTarget {
	parentRoot := wtRoot
	if parentRel != "" {
		opened, reason, _ := openVerifiedDir(wtRoot, parentRel)
		if reason != "" {
			return nil
		}
		parentRoot = opened
		defer func() { _ = parentRoot.Close() }()
	}
	f, err := parentRoot.Open(".")
	if err != nil {
		return nil
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return nil
	}
	var out []BuildOutputTarget
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, CleanStagingPrefix) {
			continue
		}
		rel := joinRel(parentRel, name)
		abs := filepath.Join(cand.WorktreePath, filepath.FromSlash(rel))
		sizeBytes, _, _ := lifecycle.MeasureDirSize(ctx, abs)
		out = append(out, BuildOutputTarget{
			WorktreePath:   cand.WorktreePath,
			RepositoryRoot: cand.RepositoryRoot,
			Branch:         cand.Branch,
			RelativePath:   rel,
			SizeBytes:      sizeBytes,
			IdleSeconds:    idleSecs,
			Action:         "skipped",
			Reason:         "leftover_staging",
			Error:          "leftover staging folder from an interrupted clean; inspect and remove manually",
		})
	}
	return out
}

// resolveOnDiskEntryName reads the directory entries of dir and returns the
// exact on-disk name matching target. A case-folded match is accepted ONLY when
// the underlying filesystem itself treats target and the on-disk entry as the
// same file (e.g. case-insensitive APFS/NTFS).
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
) (string, error) {
	if cand.Locked {
		return "locked_worktree", nil
	}
	if cand.SessionLive {
		return "session_live", nil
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
		if service.IsCode(err, service.ProtectedSessionLive) {
			return "core_workspace_live", err
		}
		return "core_workspace_indeterminate", err
	}
	if err := checkProcs(ctx, cand.WorktreePath); err != nil {
		return classifyProcessCheckError(err), err
	}
	if isKeptWarm {
		return "kept_warm", nil
	}
	if idleThreshold > 0 && usage.Idle < idleThreshold {
		return "not_idle", nil
	}
	return "", nil
}

func classifyProcessCheckError(err error) string {
	if svcErr := service.AsError(err); svcErr != nil && svcErr.Details != nil {
		if reason, _ := svcErr.Details["reason"].(string); reason == "process_working_directory_indeterminate" {
			return "process_indeterminate"
		}
	}
	return "process_live"
}

func revalidateWorktreeWithInventory(
	ctx context.Context,
	cand BuildOutputCandidate,
	inspectFn func(context.Context) (shared.Inventory, error),
	protectedNames []string,
	checkProcs func(context.Context, string) error,
	checkCore func(context.Context, *models.Config, string, string) error,
	checkSession func(context.Context, BuildOutputCandidate) (bool, error),
	checkBeforeDelete func(context.Context, BuildOutputCandidate) (string, error),
	cfg *models.Config,
) (string, error) {
	if inspectFn != nil {
		inv, err := inspectFn(ctx)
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
		if _, reason := verifyCheckoutGitDir(ctx, wtGit, cand.WorktreePath, matchedGitDir); reason != "" {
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
		if service.IsCode(err, service.ProtectedSessionLive) {
			return "core_workspace_live", err
		}
		return "core_workspace_indeterminate", err
	}
	if err := checkProcs(ctx, cand.WorktreePath); err != nil {
		return classifyProcessCheckError(err), err
	}
	if checkBeforeDelete != nil {
		if reason, err := checkBeforeDelete(ctx, cand); reason != "" {
			return reason, err
		}
	}
	return "", nil
}

// verifyCheckoutGitDir ensures the checkout's own .git backlink resolves to
// both worktreePath as its toplevel and expectedGitDir (when known) as its
// exact Git directory, returning the verified absolute gitDir.
func verifyCheckoutGitDir(ctx context.Context, wtGit *git.Git, worktreePath, expectedGitDir string) (string, string) {
	topOut, topErr := wtGit.RunWithContext(ctx, "rev-parse", "--show-toplevel")
	if topErr != nil || utils.PathKey(strings.TrimSpace(topOut)) != utils.PathKey(worktreePath) {
		return "", "worktree_changed"
	}
	gitDirOut, gdErr := wtGit.RunWithContext(ctx, "rev-parse", "--absolute-git-dir")
	if gdErr != nil {
		return "", "worktree_changed"
	}
	gitDir := strings.TrimSpace(gitDirOut)
	if gitDir == "" {
		return "", "worktree_changed"
	}
	if expectedGitDir != "" && utils.PathKey(gitDir) != utils.PathKey(expectedGitDir) {
		return "", "worktree_changed"
	}
	return gitDir, ""
}

// verifyGitBuildOutputSafety enforces the strict Git preconditions for deleting
// actualRel: HEAD and the index file must both exist and hold zero paths under
// actualRel (case-insensitively), no assume-unchanged or skip-worktree entry
// may exist under actualRel, and Git must ignore actualRel/.
func verifyGitBuildOutputSafety(
	ctx context.Context,
	wtGit *git.Git,
	worktreePath string,
	expectedGitDir string,
	actualRel string,
) string {
	gitDir, reason := verifyCheckoutGitDir(ctx, wtGit, worktreePath, expectedGitDir)
	if reason != "" {
		return reason
	}

	// 1. HEAD must exist and resolve to a tree.
	if _, err := wtGit.RunWithContext(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{tree}"); err != nil {
		return "missing_head"
	}

	// 2. The Git index file must exist as a regular non-symlink file so a
	// deleted or corrupt index can never make tracked files appear untracked.
	indexPath := filepath.Join(gitDir, "index")
	indexInfo, indexErr := os.Lstat(indexPath)
	if errors.Is(indexErr, os.ErrNotExist) {
		return "missing_index"
	}
	if indexErr != nil || !indexInfo.Mode().IsRegular() {
		return "invalid_index"
	}

	// 3. The index must hold zero hidden-change (assume-unchanged /
	// skip-worktree) entries and zero tracked entries under actualRel.
	indexOut, err := wtGit.RunWithContext(
		ctx,
		"-c", "core.fsmonitor=",
		"-c", "core.ignoreStat=false",
		"-c", "core.splitIndex=false",
		"-c", "core.hooksPath="+os.DevNull,
		"ls-files", "-v", "-z",
	)
	if err != nil {
		return "git_check_failed"
	}
	lowerPrefix := strings.ToLower(actualRel) + "/"
	for record := range strings.SplitSeq(indexOut, "\x00") {
		if len(record) < 3 || record[1] != ' ' {
			continue
		}
		tag := rune(record[0])
		relPath := record[2:]
		if !strings.EqualFold(relPath, actualRel) && !strings.HasPrefix(strings.ToLower(relPath), lowerPrefix) {
			continue
		}
		if tag == 'S' || unicode.IsLower(tag) {
			return "hidden_changes"
		}
		return "has_tracked_files"
	}

	// 4. HEAD must contain zero paths at or under actualRel (case-insensitively).
	headTreeOut, err := wtGit.RunWithContext(ctx, "ls-tree", "-r", "-z", "--name-only", "HEAD")
	if err != nil {
		return "git_check_failed"
	}
	if pathListMatchesFolder(headTreeOut, actualRel) {
		return "has_tracked_files"
	}

	// 5. Git must ignore actualRel as a directory (trailing slash matches both
	// "dir/" and "dir" rules even after baseName has been renamed aside).
	if _, err := wtGit.RunWithContext(ctx, "check-ignore", "-q", "--", actualRel+"/"); err != nil {
		return "not_ignored"
	}
	return ""
}

func pathListMatchesFolder(nulSeparated, actualRel string) bool {
	lowerPrefix := strings.ToLower(actualRel) + "/"
	for p := range strings.SplitSeq(nulSeparated, "\x00") {
		if p == "" {
			continue
		}
		if strings.EqualFold(p, actualRel) || strings.HasPrefix(strings.ToLower(p), lowerPrefix) {
			return true
		}
	}
	return false
}

// verifySafeBuildOutputDir runs Git safety checks plus a rooted non-symlink
// scan of baseName for nested Git repositories, unreadable entries, and
// recent modifications within idleThreshold.
func verifySafeBuildOutputDir(
	ctx context.Context,
	wtGit *git.Git,
	worktreePath string,
	expectedGitDir string,
	parentRoot *os.Root,
	baseName string,
	actualRel string,
	idleThreshold time.Duration,
	now time.Time,
) string {
	if reason := verifyGitBuildOutputSafety(ctx, wtGit, worktreePath, expectedGitDir, actualRel); reason != "" {
		return reason
	}
	targetRoot, err := fslink.OpenRootNoFollow(parentRoot, baseName)
	if errors.Is(err, fslink.ErrIsLink) {
		return "symlink"
	}
	if err != nil {
		return "unreadable"
	}
	defer func() { _ = targetRoot.Close() }()

	reason, newestMod := scanRootForNestedGitAndFreshness(ctx, targetRoot, 0)
	if reason != "" {
		return reason
	}
	if idleThreshold > 0 && !newestMod.IsZero() && now.Sub(newestMod) < idleThreshold {
		return "not_idle"
	}
	return ""
}

// checkDirIsNestedGitRepo checks whether dir contains a .git entry (matched
// case-insensitively) or looks like a bare/administrative Git repository root.
func checkDirIsNestedGitRepo(dir *os.Root) (string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return "unreadable", err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return "unreadable", readErr
	}
	if hasNestedGitMarker(dir, entries) {
		return "nested_git_repo", nil
	}
	return "", nil
}

// scanRootForNestedGitAndFreshness walks root strictly without following
// symlinks, failing closed on any read error, excessive depth, nested .git
// marker (case-insensitive), or bare/admin Git repository, and returning the
// newest modification time seen inside root.
func scanRootForNestedGitAndFreshness(ctx context.Context, root *os.Root, depth int) (string, time.Time) {
	if ctx.Err() != nil {
		return "canceled", time.Time{}
	}
	if depth > 64 {
		return "unreadable", time.Time{}
	}
	var newest time.Time
	if dotInfo, err := root.Lstat("."); err == nil {
		newest = dotInfo.ModTime()
	} else {
		return "unreadable", time.Time{}
	}

	f, err := root.Open(".")
	if err != nil {
		return "unreadable", time.Time{}
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return "unreadable", time.Time{}
	}
	if hasNestedGitMarker(root, entries) {
		return "nested_git_repo", time.Time{}
	}

	for _, entry := range entries {
		name := entry.Name()
		info, infoErr := root.Lstat(name)
		if infoErr != nil {
			return "unreadable", time.Time{}
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			sub, openErr := fslink.OpenRootNoFollow(root, name)
			if errors.Is(openErr, fslink.ErrIsLink) {
				continue
			}
			if openErr != nil {
				return "unreadable", time.Time{}
			}
			reason, subNewest := scanRootForNestedGitAndFreshness(ctx, sub, depth+1)
			_ = sub.Close()
			if reason != "" {
				return reason, time.Time{}
			}
			if subNewest.After(newest) {
				newest = subNewest
			}
		}
	}
	return "", newest
}

// hasNestedGitMarker reports whether entries inside dir contain a .git entry
// (any letter case, file, directory, or symlink) or bare/admin Git repository
// metadata (HEAD + objects/ + refs/, or HEAD + commondir + gitdir).
func hasNestedGitMarker(dir *os.Root, entries []os.DirEntry) bool {
	var headName, objectsName, refsName, commonDirName, gitDirName string
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.EqualFold(name, ".git"):
			return true
		case strings.EqualFold(name, "HEAD") && headName == "":
			headName = name
		case strings.EqualFold(name, "objects") && objectsName == "":
			objectsName = name
		case strings.EqualFold(name, "refs") && refsName == "":
			refsName = name
		case strings.EqualFold(name, "commondir") && commonDirName == "":
			commonDirName = name
		case strings.EqualFold(name, "gitdir") && gitDirName == "":
			gitDirName = name
		}
	}
	if headName == "" {
		return false
	}
	headInfo, err := dir.Lstat(headName)
	if err != nil || headInfo.Mode()&os.ModeSymlink != 0 || !headInfo.Mode().IsRegular() {
		return false
	}
	if objectsName != "" && refsName != "" {
		objInfo, objErr := dir.Lstat(objectsName)
		refsInfo, refsErr := dir.Lstat(refsName)
		if objErr == nil && refsErr == nil &&
			objInfo.Mode()&os.ModeSymlink == 0 && objInfo.IsDir() &&
			refsInfo.Mode()&os.ModeSymlink == 0 && refsInfo.IsDir() {
			return true
		}
	}
	if commonDirName != "" && gitDirName != "" {
		cInfo, cErr := dir.Lstat(commonDirName)
		gInfo, gErr := dir.Lstat(gitDirName)
		if cErr == nil && gErr == nil &&
			cInfo.Mode()&os.ModeSymlink == 0 && cInfo.Mode().IsRegular() &&
			gInfo.Mode()&os.ModeSymlink == 0 && gInfo.Mode().IsRegular() {
			return true
		}
	}
	return false
}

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

func normalizeBuildOutputRel(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return ""
	}
	// Reject glob metacharacters: only literal folder paths are permitted.
	if strings.ContainsAny(trimmed, "*?[]") {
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
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") || strings.HasPrefix(part, CleanStagingPrefix) {
			return ""
		}
	}
	return slashed
}

func makeStagingName(baseName string) (string, error) {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	var safe strings.Builder
	for _, r := range baseName {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			safe.WriteRune(r)
		} else {
			safe.WriteByte('_')
		}
		if safe.Len() >= 24 {
			break
		}
	}
	label := strings.Trim(safe.String(), ".")
	if label == "" {
		label = "dir"
	}
	return CleanStagingPrefix + label + "-" + hex.EncodeToString(raw[:]), nil
}

func relParentDir(rel string) string {
	idx := strings.LastIndexByte(rel, '/')
	if idx < 0 {
		return ""
	}
	return rel[:idx]
}

func joinRel(parentRel, name string) string {
	if parentRel == "" {
		return name
	}
	return parentRel + "/" + name
}

func isCoveredByAncestor(rel string, ancestors []string) bool {
	lower := strings.ToLower(rel)
	for _, anc := range ancestors {
		if strings.HasPrefix(lower, strings.ToLower(anc)+"/") {
			return true
		}
	}
	return false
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
