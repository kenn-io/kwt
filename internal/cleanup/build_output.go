// Package cleanup clears idle worktree build outputs and guards the shared Go
// build cache.
package cleanup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/fslink"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

// BuildOutputTarget represents one configured build output folder inside a
// worktree.
type BuildOutputTarget struct {
	WorktreePath   string   `json:"worktree_path"`
	RepositoryRoot string   `json:"repository_root"`
	Branch         string   `json:"branch,omitempty"`
	RelativePath   string   `json:"relative_path"`
	SizeBytes      int64    `json:"size_bytes"`
	IdleSeconds    int64    `json:"idle_seconds"`
	Action         string   `json:"action"` // "would_clean", "cleaned", "skipped", "failed"
	Reason         string   `json:"reason,omitempty"`
	Remaining      []string `json:"remaining,omitempty"`
	Error          string   `json:"error,omitempty"`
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
	// BeforeGitClean runs in tests immediately before invoking `git clean` on a
	// target folder.
	BeforeGitClean func(context.Context, string) error
	Config         *models.Config
}

// CleanBuildOutputs previews or removes Git-ignored files inside explicitly
// configured build_output folders of idle worktrees using:
//
//	git -c core.fsmonitor= -c core.hooksPath= --literal-pathspecs clean -d -X (-n|-f) -- ./<folder>/
//
// It refuses invalid config paths, symlinks or paths resolving outside the
// worktree, missing or unreadable Git indexes, and active/non-idle worktrees.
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

		// Refuse any symlink or junction anywhere along the path to the checkout.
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

		wtCanon, canonErr := filepath.EvalSymlinks(cand.WorktreePath)
		if canonErr != nil {
			results = append(results, BuildOutputTarget{
				WorktreePath:   cand.WorktreePath,
				RepositoryRoot: cand.RepositoryRoot,
				Branch:         cand.Branch,
				RelativePath:   ".",
				IdleSeconds:    idleSecs,
				Action:         "skipped",
				Reason:         "unreadable",
				Error:          canonErr.Error(),
			})
			continue
		}

		// Order valid relative paths shallowest-first so overlapping previews do
		// not double-count reclaimed bytes.
		var validRels []string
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
			validRels = append(validRels, rel)
		}
		slices.SortFunc(validRels, func(a, b string) int {
			da, db := strings.Count(a, "/"), strings.Count(b, "/")
			if da != db {
				return da - db
			}
			return strings.Compare(a, b)
		})

		// Refresh worktree idle measurement before acting on this checkout so
		// edits arriving while earlier checkouts were cleaned are noticed.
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

		var seenDirs []os.FileInfo
		var wouldCleanAncestors []string

		for _, rel := range validRels {
			if err := ctx.Err(); err != nil {
				return results, totalReclaimed, err
			}

			absDir, dirInfo, pathReason, pathErr := resolveContainedTargetDir(cand.WorktreePath, wtCanon, rel)
			if pathReason == "not_exist" {
				continue
			}
			if pathReason != "" {
				errMsg := ""
				if pathErr != nil {
					errMsg = pathErr.Error()
				}
				results = append(results, BuildOutputTarget{
					WorktreePath:   cand.WorktreePath,
					RepositoryRoot: cand.RepositoryRoot,
					Branch:         cand.Branch,
					RelativePath:   rel,
					IdleSeconds:    idleSecs,
					Action:         "skipped",
					Reason:         pathReason,
					Error:          errMsg,
				})
				continue
			}

			// Deduplicate case-folded aliases on case-insensitive filesystems.
			duplicate := false
			for _, prev := range seenDirs {
				if os.SameFile(prev, dirInfo) {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			seenDirs = append(seenDirs, dirInfo)

			target := BuildOutputTarget{
				WorktreePath:   cand.WorktreePath,
				RepositoryRoot: cand.RepositoryRoot,
				Branch:         cand.Branch,
				RelativePath:   rel,
				IdleSeconds:    idleSecs,
			}

			if skipReason != "" {
				sizeBytes, _, _ := lifecycle.MeasureDirSize(ctx, absDir)
				target.SizeBytes = sizeBytes
				target.Action = "skipped"
				target.Reason = skipReason
				if skipErr != nil {
					target.Error = skipErr.Error()
				}
				results = append(results, target)
				continue
			}

			if reason, idxErr := verifyWorktreeGitIndex(ctx, wtGit, cand.WorktreePath, cand.ExpectedGitDir); reason != "" {
				target.Action = "skipped"
				target.Reason = reason
				if idxErr != nil {
					target.Error = idxErr.Error()
				}
				results = append(results, target)
				continue
			}

			if opts.DryRun {
				previewTarget(ctx, wtGit, cand.WorktreePath, rel, &target, &totalReclaimed, &wouldCleanAncestors)
				results = append(results, target)
				continue
			}

			cleanTargetWithGit(
				ctx,
				cand,
				protectedNames,
				wtCanon,
				rel,
				absDir,
				opts,
				nowFn,
				checkProcs,
				checkCore,
				&target,
				&totalReclaimed,
			)
			results = append(results, target)
		}
	}
	return results, totalReclaimed, nil
}

func previewTarget(
	ctx context.Context,
	wtGit *git.Git,
	worktreePath string,
	rel string,
	target *BuildOutputTarget,
	totalReclaimed *int64,
	wouldCleanAncestors *[]string,
) {
	parsed, err := runGitClean(ctx, wtGit, rel, true)
	if err != nil {
		target.Action = "failed"
		target.Reason = "git_clean_failed"
		target.Error = err.Error()
		target.Remaining = listRemainingEntries(worktreePath, rel)
		return
	}
	if parsed.removedCount == 0 {
		target.Action = "skipped"
		if parsed.skippedRepoCount > 0 {
			target.Reason = "nested_git_repo"
			target.Remaining = parsed.skippedRepos
		} else {
			target.Reason = "nothing_to_clean"
		}
		return
	}

	var sizeBytes int64
	for _, p := range parsed.removedPaths {
		abs := filepath.Join(worktreePath, filepath.FromSlash(strings.TrimSuffix(p, "/")))
		info, statErr := os.Lstat(abs)
		if statErr != nil {
			continue
		}
		if info.IsDir() {
			n, _, _ := lifecycle.MeasureDirSize(ctx, abs)
			sizeBytes += n
		} else {
			sizeBytes += info.Size()
		}
	}
	target.SizeBytes = sizeBytes
	target.Action = "would_clean"
	if !isCoveredByAncestor(rel, *wouldCleanAncestors) {
		*totalReclaimed += sizeBytes
		*wouldCleanAncestors = append(*wouldCleanAncestors, rel)
	}
}

func cleanTargetWithGit(
	ctx context.Context,
	cand BuildOutputCandidate,
	protectedNames []string,
	wtCanon string,
	rel string,
	absDir string,
	opts BuildOutputOptions,
	nowFn func() time.Time,
	checkProcs func(context.Context, string) error,
	checkCore func(context.Context, *models.Config, string, string) error,
	target *BuildOutputTarget,
	totalReclaimed *int64,
) {
	runCoordinated := func(inspectFn func(context.Context) (shared.Inventory, error)) {
		if reason, rErr := revalidateWorktreeWithInventory(ctx, cand, inspectFn, protectedNames, checkProcs, checkCore, opts.CheckSession, opts.CheckBeforeDelete, opts.Config); reason != "" {
			target.Action = "skipped"
			target.Reason = reason
			if rErr != nil {
				target.Error = rErr.Error()
			}
			return
		}
		if _, _, pathReason, pathErr := resolveContainedTargetDir(cand.WorktreePath, wtCanon, rel); pathReason != "" {
			target.Action = "skipped"
			if pathReason == "not_exist" {
				pathReason = "nothing_to_clean"
			}
			target.Reason = pathReason
			if pathErr != nil {
				target.Error = pathErr.Error()
			}
			return
		}
		wtGit := git.NewForInventory(ctx, cand.WorktreePath, protectedNames)
		if reason, idxErr := verifyWorktreeGitIndex(ctx, wtGit, cand.WorktreePath, cand.ExpectedGitDir); reason != "" {
			target.Action = "skipped"
			target.Reason = reason
			if idxErr != nil {
				target.Error = idxErr.Error()
			}
			return
		}

		beforeBytes, newestMod, sizeErr := lifecycle.MeasureDirSize(ctx, absDir)
		if sizeErr == nil && opts.IdleThreshold > 0 && !newestMod.IsZero() && nowFn().Sub(newestMod) < opts.IdleThreshold {
			target.SizeBytes = beforeBytes
			target.Action = "skipped"
			target.Reason = "not_idle"
			return
		}

		if opts.BeforeGitClean != nil {
			if hookErr := opts.BeforeGitClean(ctx, absDir); hookErr != nil {
				target.Action = "failed"
				target.Reason = "before_clean_failed"
				target.Error = hookErr.Error()
				return
			}
		}

		parsed, cleanErr := runGitClean(ctx, wtGit, rel, false)

		var afterBytes int64
		if _, statErr := os.Lstat(absDir); statErr == nil {
			afterBytes, _, _ = lifecycle.MeasureDirSize(ctx, absDir)
		}
		reclaimed := max(int64(0), beforeBytes-afterBytes)
		remaining := listRemainingEntries(cand.WorktreePath, rel)

		if cleanErr != nil {
			target.SizeBytes = reclaimed
			*totalReclaimed += reclaimed
			target.Action = "failed"
			target.Reason = "git_clean_failed"
			target.Remaining = remaining
			if len(remaining) > 0 {
				target.Error = fmt.Sprintf("%v; remaining: %s", cleanErr, strings.Join(remaining, ", "))
			} else {
				target.Error = cleanErr.Error()
			}
			return
		}

		if parsed.removedCount == 0 {
			target.Action = "skipped"
			if parsed.skippedRepoCount > 0 {
				target.Reason = "nested_git_repo"
				target.Remaining = parsed.skippedRepos
			} else {
				target.Reason = "nothing_to_clean"
				target.Remaining = remaining
			}
			return
		}

		target.SizeBytes = reclaimed
		*totalReclaimed += reclaimed
		target.Action = "cleaned"
		target.Remaining = remaining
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
}

type gitCleanResult struct {
	removedCount     int
	removedPaths     []string
	skippedRepoCount int
	skippedRepos     []string
}

type gitCleanStreamParser struct {
	dryRun bool
	buf    bytes.Buffer
	res    gitCleanResult
}

func (p *gitCleanStreamParser) Write(data []byte) (int, error) {
	p.buf.Write(data)
	for {
		line, err := p.buf.ReadString('\n')
		if err != nil {
			// Put partial line back until next Write or Flush.
			p.buf.WriteString(line)
			break
		}
		p.parseLine(strings.TrimRight(line, "\r\n"))
	}
	return len(data), nil
}

func (p *gitCleanStreamParser) flush() {
	if p.buf.Len() > 0 {
		p.parseLine(strings.TrimRight(p.buf.String(), "\r\n"))
		p.buf.Reset()
	}
}

func (p *gitCleanStreamParser) parseLine(line string) {
	const (
		wouldRemovePrefix = "Would remove "
		removingPrefix    = "Removing "
		wouldSkipPrefix   = "Would skip repository "
		skippingPrefix    = "Skipping repository "
	)
	switch {
	case strings.HasPrefix(line, wouldRemovePrefix):
		p.res.removedCount++
		if p.dryRun {
			p.res.removedPaths = append(p.res.removedPaths, unquoteGitPath(strings.TrimPrefix(line, wouldRemovePrefix)))
		}
	case strings.HasPrefix(line, removingPrefix):
		p.res.removedCount++
	case strings.HasPrefix(line, wouldSkipPrefix):
		p.res.skippedRepoCount++
		if len(p.res.skippedRepos) < 20 {
			p.res.skippedRepos = append(p.res.skippedRepos, unquoteGitPath(strings.TrimPrefix(line, wouldSkipPrefix)))
		}
	case strings.HasPrefix(line, skippingPrefix):
		p.res.skippedRepoCount++
		if len(p.res.skippedRepos) < 20 {
			p.res.skippedRepos = append(p.res.skippedRepos, unquoteGitPath(strings.TrimPrefix(line, skippingPrefix)))
		}
	}
}

func unquoteGitPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		if unquoted, err := strconv.Unquote(trimmed); err == nil {
			return unquoted
		}
	}
	return trimmed
}

func runGitClean(ctx context.Context, wtGit *git.Git, rel string, dryRun bool) (gitCleanResult, error) {
	if err := ctx.Err(); err != nil {
		return gitCleanResult{}, err
	}
	modeFlag := "-f"
	if dryRun {
		modeFlag = "-n"
	}
	parser := &gitCleanStreamParser{dryRun: dryRun}
	err := wtGit.RunToWriterWithEnvironment(
		parser,
		map[string]string{"LC_ALL": "C"},
		"-c", "core.fsmonitor=",
		"-c", "core.hooksPath=",
		"--literal-pathspecs",
		"clean", "-d", "-X", modeFlag, "--", "./"+rel+"/",
	)
	parser.flush()
	return parser.res, err
}

// resolveContainedTargetDir verifies that no path component of rel inside
// worktreePath is a symlink, that the target exists and is a directory, and
// that its canonical path resolves strictly inside wtCanon.
func resolveContainedTargetDir(worktreePath, wtCanon, rel string) (string, os.FileInfo, string, error) {
	hasSym, symErr := pathHasSymlinkComponent(worktreePath)
	if symErr != nil {
		return "", nil, "unreadable", symErr
	}
	if hasSym {
		return "", nil, "symlink", nil
	}
	wtRoot, openErr := fslink.OpenRoot(worktreePath)
	if openErr != nil {
		if errors.Is(openErr, fslink.ErrIsLink) {
			return "", nil, "symlink", openErr
		}
		return "", nil, "unreadable", openErr
	}
	defer func() { _ = wtRoot.Close() }()

	parts := strings.Split(rel, "/")
	cur := wtRoot
	closeCur := func() {
		if cur != wtRoot && cur != nil {
			_ = cur.Close()
		}
	}
	defer closeCur()

	for i, part := range parts {
		if i < len(parts)-1 {
			next, err := fslink.OpenRootNoFollow(cur, part)
			if errors.Is(err, os.ErrNotExist) {
				return "", nil, "not_exist", nil
			}
			if errors.Is(err, fslink.ErrIsLink) {
				return "", nil, "symlink", err
			}
			if err != nil {
				return "", nil, "unreadable", err
			}
			closeCur()
			cur = next
			continue
		}
		info, statErr := cur.Lstat(part)
		if errors.Is(statErr, os.ErrNotExist) {
			return "", nil, "not_exist", nil
		}
		if statErr != nil {
			return "", nil, "unreadable", statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", nil, "symlink", nil
		}
		if !info.IsDir() {
			return "", nil, "not_directory", nil
		}
		absDir := filepath.Join(worktreePath, filepath.FromSlash(rel))
		resolved, evalErr := filepath.EvalSymlinks(absDir)
		if evalErr != nil {
			return "", nil, "unreadable", evalErr
		}
		relToWT, relErr := filepath.Rel(wtCanon, resolved)
		if relErr != nil || relToWT == "." || !filepath.IsLocal(relToWT) {
			return "", nil, "outside_worktree", fmt.Errorf("folder %q resolves outside worktree %q", rel, worktreePath)
		}
		return absDir, info, "", nil
	}
	return "", nil, "invalid_path", nil
}

// verifyWorktreeGitIndex checks that the checkout's Git backlink matches
// worktreePath/expectedGitDir and that the effective Git index exists (when
// HEAD has a commit) and can be read and parsed by Git.
func verifyWorktreeGitIndex(ctx context.Context, wtGit *git.Git, worktreePath, expectedGitDir string) (string, error) {
	if _, reason := verifyCheckoutGitDir(ctx, wtGit, worktreePath, expectedGitDir); reason != "" {
		return reason, nil
	}
	idxOut, err := wtGit.RunWithContext(ctx, "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "rev-parse", "--git-path", "index")
	if err != nil {
		return "unreadable_index", err
	}
	indexPath := strings.TrimSpace(idxOut)
	if indexPath == "" {
		return "unreadable_index", errors.New("empty git index path")
	}
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(worktreePath, filepath.FromSlash(indexPath))
	}

	info, statErr := os.Lstat(indexPath)
	if errors.Is(statErr, os.ErrNotExist) {
		// Allow a missing index ONLY on a valid unborn branch (no commit in HEAD).
		if _, headErr := wtGit.RunWithContext(ctx, "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "rev-parse", "--verify", "--quiet", "HEAD^{tree}"); headErr == nil {
			return "missing_index", nil
		}
		if _, symErr := wtGit.RunWithContext(ctx, "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "symbolic-ref", "--quiet", "HEAD"); symErr != nil {
			return "missing_index", symErr
		}
		return "", nil
	}
	if statErr != nil {
		return "unreadable_index", statErr
	}
	if !info.Mode().IsRegular() {
		return "unreadable_index", fmt.Errorf("git index %q is not a regular file", indexPath)
	}
	if _, lsErr := wtGit.RunWithContext(ctx, "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "ls-files", "-s", "--"); lsErr != nil {
		return "unreadable_index", lsErr
	}
	return "", nil
}

func listRemainingEntries(worktreePath, rel string) []string {
	absDir := filepath.Join(worktreePath, filepath.FromSlash(rel))
	info, err := os.Lstat(absDir)
	if err != nil {
		return nil
	}
	if !info.IsDir() {
		return []string{rel}
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return []string{rel}
	}
	const maxReported = 20
	remaining := make([]string, 0, min(len(entries), maxReported))
	for _, entry := range entries {
		if len(remaining) >= maxReported {
			remaining = append(remaining, fmt.Sprintf("... (%d total entries)", len(entries)))
			break
		}
		child := rel + "/" + entry.Name()
		if entry.IsDir() {
			child += "/"
		}
		remaining = append(remaining, child)
	}
	return remaining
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

func verifyCheckoutGitDir(ctx context.Context, wtGit *git.Git, worktreePath, expectedGitDir string) (string, string) {
	topOut, topErr := wtGit.RunWithContext(ctx, "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "rev-parse", "--show-toplevel")
	if topErr != nil || utils.PathKey(strings.TrimSpace(topOut)) != utils.PathKey(worktreePath) {
		return "", "worktree_changed"
	}
	gitDirOut, gdErr := wtGit.RunWithContext(ctx, "-c", "core.fsmonitor=", "-c", "core.hooksPath=", "rev-parse", "--absolute-git-dir")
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
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return ""
		}
	}
	return slashed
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
