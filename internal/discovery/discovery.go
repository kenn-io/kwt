// Package discovery provides filesystem-based global worktree discovery.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// GlobalWorktreeEntry represents a discovered worktree.
type GlobalWorktreeEntry struct {
	RepositoryURL    string              // Full repository URL
	RepositoryInfo   *url.RepositoryInfo // Parsed repository information
	Branch           string
	Path             string
	CommitHash       string
	IsMain           bool
	CreatedAt        time.Time // Worktree directory modification time
	Generation       string    // Durable worktree registration identity
	Unreadable       bool      // Checkout or .git backlink could not be read
	UnreadableReason string    // Diagnostic reason when Unreadable is true
	// UnresponsiveRepository is the folder of the entry's repository when that
	// did not respond in time. The entry's branch is then unknown.
	UnresponsiveRepository string
	Endpoint               workspaceRuntime.Endpoint
	TmuxSessionLive        bool // Liveness from the same observation as TmuxEndpoint.
	// Protected is derived from the inventory attachment policy. Socket names
	// are addresses and must not be used to infer workspace protection.
	Protected bool
}

// UnreadablePath records a candidate worktree directory under BaseDir whose
// metadata could not be read due to permissions, I/O errors, or probe timeout.
type UnreadablePath struct {
	Path   string
	Reason string
}

// GlobalPathScan separates readable worktree directories from unreadable ones
// encountered while traversing the configured global worktree base directory.
type GlobalPathScan struct {
	Paths      []string
	Unreadable []UnreadablePath
}

type globalScanMode int

const (
	// scanLenient continues past malformed metadata and records unreadable
	// subdirectories or .git files instead of aborting.
	scanLenient globalScanMode = iota
	// scanStrictAllowUnreadable rejects malformed .git files, dangling .git
	// symlinks, and unexpected metadata or traversal errors, while separating
	// permission/I/O/timeout failures into Unreadable.
	scanStrictAllowUnreadable
	// scanReportMalformed is scanStrictAllowUnreadable, except that a folder
	// below the base directory whose .git is malformed, a link to a file, or not a
	// file at all is a candidate, so the caller can report it.
	scanReportMalformed
	// scanStrictAll rejects every metadata, traversal, and unreadable error.
	scanStrictAll
)

func (m globalScanMode) rejectMalformed() bool {
	return m != scanLenient
}

func (m globalScanMode) rejectUnreadable() bool {
	return m == scanStrictAll
}

type worktreeCandidate struct {
	path             string
	gitDir           string // from the .git entry
	isMain           bool
	unreadable       bool
	unreadableReason string
}

type snapshottedWorktree struct {
	worktree     models.Worktree
	identity     CheckoutIdentity
	unresponsive string // see GlobalWorktreeEntry.UnresponsiveRepository
}

func unreadableSnapshot(path, reason string) snapshottedWorktree {
	return snapshottedWorktree{worktree: models.Worktree{
		Path: path, Unreadable: true, UnreadableReason: reason,
	}}
}

var (
	walkGlobalWorktreePaths func(string, filepath.WalkFunc) error
	statGlobalWorktreeGit   func(string) (os.FileInfo, error)
	readGlobalWorktreeGit   func(string) ([]byte, error)
)

// DiscoverGlobalWorktrees finds all worktrees in the configured base
// directory. projects carries the registered projects so repository identity
// follows the single registered-identity precedence (a registered canonical
// identity wins over a fork origin; see worktree.RepositoryInfoWithProjects);
// pass nil when no registry is available.
func DiscoverGlobalWorktrees(baseDir string, projects []models.Project) ([]*GlobalWorktreeEntry, error) {
	return DiscoverGlobalWorktreesContext(context.Background(), baseDir, projects)
}

// DiscoverGlobalWorktreesContext finds all worktrees while allowing callers
// to stop filesystem traversal, lock waits, and Git subprocesses.
func DiscoverGlobalWorktreesContext(
	ctx context.Context,
	baseDir string,
	projects []models.Project,
	protectedNames ...string,
) ([]*GlobalWorktreeEntry, error) {
	candidates, unreadable, err := scanGlobalWorktreeCandidates(ctx, baseDir, scanLenient)
	if err != nil {
		return nil, err
	}

	snapshots, err := snapshotCandidateWorktrees(ctx, candidates, unreadable, projects, protectedNames)
	if err != nil {
		return nil, err
	}

	unreadableByPath := make(map[string]string, len(unreadable))
	for _, u := range unreadable {
		unreadableByPath[utils.PathKey(u.Path)] = u.Reason
	}
	allCandidates := make([]worktreeCandidate, 0, len(candidates)+len(unreadable))
	allCandidates = append(allCandidates, candidates...)
	for _, u := range unreadable {
		allCandidates = append(allCandidates, worktreeCandidate{
			path:             u.Path,
			unreadable:       true,
			unreadableReason: u.Reason,
		})
	}

	return extractWorktreeCandidates(
		ctx,
		allCandidates,
		projects,
		func(
			_ context.Context,
			path string,
			_ []models.Project,
		) (*GlobalWorktreeEntry, error) {
			key := utils.PathKey(path)
			unreadableReason, isUnreadable := unreadableByPath[key]
			snapshot, ok := snapshots[key]
			if !ok {
				if isUnreadable {
					return &GlobalWorktreeEntry{
						Path:             path,
						Unreadable:       true,
						UnreadableReason: unreadableReason,
					}, nil
				}
				return nil, fmt.Errorf("worktree disappeared during discovery")
			}
			wt := snapshot.worktree
			if isUnreadable && !wt.Unreadable {
				wt.Unreadable = true
				wt.UnreadableReason = unreadableReason
			}
			entry := newGlobalWorktreeEntry(wt, snapshot.identity)
			entry.UnresponsiveRepository = snapshot.unresponsive
			return entry, nil
		},
	)
}

// ScanGlobalWorktreePathsContext traverses baseDir and returns readable
// worktree paths alongside any unreadable candidate paths, using bounded
// parallel backlink probes. Malformed .git files, dangling .git symlinks,
// unexpected metadata errors, and an unreadable scan root return an error.
func ScanGlobalWorktreePathsContext(ctx context.Context, baseDir string) (GlobalPathScan, error) {
	return scanGlobalWorktreePaths(ctx, baseDir, scanStrictAllowUnreadable)
}

// ScanGlobalWorktreePathsForDoctor is ScanGlobalWorktreePathsContext, except that
// it also returns the folders below baseDir whose .git is unusable.
func ScanGlobalWorktreePathsForDoctor(ctx context.Context, baseDir string) (GlobalPathScan, error) {
	return scanGlobalWorktreePaths(ctx, baseDir, scanReportMalformed)
}

func scanGlobalWorktreePaths(ctx context.Context, baseDir string, mode globalScanMode) (GlobalPathScan, error) {
	candidates, unreadable, err := scanGlobalWorktreeCandidates(ctx, baseDir, mode)
	if err != nil {
		return GlobalPathScan{}, err
	}
	paths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		paths = append(paths, candidate.path)
	}
	return GlobalPathScan{Paths: paths, Unreadable: unreadable}, nil
}

// FindGlobalWorktreePaths returns filesystem worktree candidates without
// snapshotting repositories or initializing durable generations.
func FindGlobalWorktreePaths(baseDir string) ([]string, error) {
	candidates, _, err := scanGlobalWorktreeCandidates(context.Background(), baseDir, scanLenient)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		paths = append(paths, candidate.path)
	}
	return paths, nil
}

// FindGlobalWorktreePathsStrict returns filesystem worktree candidates only
// when the complete configured tree can be traversed and inspected.
func FindGlobalWorktreePathsStrict(baseDir string) ([]string, error) {
	candidates, _, err := scanGlobalWorktreeCandidates(context.Background(), baseDir, scanStrictAll)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		paths = append(paths, candidate.path)
	}
	return paths, nil
}

func scanGlobalWorktreeCandidates(
	ctx context.Context,
	baseDir string,
	mode globalScanMode,
) ([]worktreeCandidate, []UnreadablePath, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if baseDir == "" {
		return nil, nil, fmt.Errorf("base directory not configured")
	}

	// Expand path (handles ~, env vars, and relative paths)
	expandedPath, err := utils.ExpandPath(baseDir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to expand base directory path: %w", err)
	}
	baseDir = expandedPath

	// Inspect the link itself before resolving the root so we distinguish a
	// genuinely absent directory (empty tree) from an unreadable root or
	// dangling symlink (must fail rather than masquerading as empty).
	baseInfo, err := os.Lstat(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []worktreeCandidate{}, nil, nil
		}
		return nil, nil, fmt.Errorf("inspect base directory %s: %w", baseDir, err)
	}
	if baseInfo.Mode()&os.ModeSymlink != 0 {
		resolved, resolveErr := filepath.EvalSymlinks(baseDir)
		if resolveErr != nil {
			return nil, nil, fmt.Errorf("resolve base directory %s: %w", baseDir, resolveErr)
		}
		baseDir = resolved
	}

	if walkGlobalWorktreePaths == nil && statGlobalWorktreeGit == nil && readGlobalWorktreeGit == nil {
		return scanGlobalTreeBounded(ctx, baseDir, mode)
	}
	return scanGlobalTreeWithHooks(ctx, baseDir, mode)
}

// scanGlobalTreeBounded walks baseDir level-by-level using bounded directory
// listings and bounded parallel .git reads so slow or permission-gated
// subdirectories cannot hang traversal or starve healthy worktrees.
func scanGlobalTreeBounded(
	ctx context.Context,
	baseDir string,
	mode globalScanMode,
) ([]worktreeCandidate, []UnreadablePath, error) {
	type dirScanResult struct {
		candidate  *worktreeCandidate
		unreadable *UnreadablePath
		subdirs    []string
		err        error
	}

	inspectDir := func(dir string) dirScanResult {
		probe, err := shared.ProbeWorktreeDotGit(ctx, dir)
		if err != nil {
			return dirScanResult{err: err}
		}
		gitPath := filepath.Join(dir, ".git")
		if probe.Unreadable {
			unreadableErr := probe.UnreadableErr
			if unreadableErr == nil {
				unreadableErr = &shared.BacklinkUnreadableError{
					Path:   dir,
					Reason: probe.UnreadableReason,
				}
			}
			if mode.rejectUnreadable() {
				return dirScanResult{err: fmt.Errorf("read linked worktree metadata %s: %w", gitPath, unreadableErr)}
			}
			if dir == baseDir {
				return dirScanResult{err: fmt.Errorf("inspect base directory %s: %w", dir, unreadableErr)}
			}
			return dirScanResult{unreadable: &UnreadablePath{Path: dir, Reason: probe.UnreadableReason}}
		}
		malformed := probe.Err != nil || probe.DanglingLink || probe.Exists && !probe.IsDir && probe.Target == ""
		if mode == scanReportMalformed && malformed && dir != baseDir {
			return dirScanResult{candidate: &worktreeCandidate{path: dir}}
		}
		if probe.Err != nil {
			if mode.rejectMalformed() {
				return dirScanResult{err: fmt.Errorf("inspect worktree metadata %s: %w", gitPath, probe.Err)}
			}
		} else if probe.DanglingLink {
			if mode.rejectMalformed() {
				return dirScanResult{err: fmt.Errorf("inspect worktree metadata %s: %w", gitPath, os.ErrNotExist)}
			}
		} else if probe.Exists {
			if probe.IsDir {
				return dirScanResult{candidate: &worktreeCandidate{path: dir, gitDir: probe.Target, isMain: true}}
			}
			if probe.Target == "" {
				if mode.rejectMalformed() {
					return dirScanResult{err: fmt.Errorf("invalid linked worktree metadata %s", gitPath)}
				}
			} else if !isSubmoduleGitDir(probe.Target) {
				return dirScanResult{candidate: &worktreeCandidate{path: dir, gitDir: probe.Target}}
			}
		}

		entries, readErr := shared.ReadDirBounded(ctx, dir)
		if readErr != nil {
			if mode.rejectUnreadable() {
				return dirScanResult{err: readErr}
			}
			if dir == baseDir {
				return dirScanResult{err: fmt.Errorf("read base directory %s: %w", dir, readErr)}
			}
			if shared.IsBacklinkUnreadable(readErr) {
				return dirScanResult{unreadable: &UnreadablePath{
					Path:   dir,
					Reason: shared.BacklinkUnreadableReason(readErr),
				}}
			}
			if mode.rejectMalformed() {
				return dirScanResult{err: readErr}
			}
			return dirScanResult{}
		}
		subdirs := make([]string, 0, len(entries))
		for _, entry := range entries {
			if !entry.IsDir() || entry.Name() == ".git" || isManagedTrashDir(filepath.Join(dir, entry.Name()), entry.Name()) {
				continue
			}
			subdirs = append(subdirs, filepath.Join(dir, entry.Name()))
		}
		return dirScanResult{subdirs: subdirs}
	}

	var (
		candidates []worktreeCandidate
		unreadable []UnreadablePath
	)
	frontier := []string{baseDir}

	const maxWorkers = 16
	for len(frontier) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		results := make([]dirScanResult, len(frontier))
		if len(frontier) == 1 {
			results[0] = inspectDir(frontier[0])
		} else {
			workerCount := min(len(frontier), maxWorkers)
			jobs := make(chan int)
			var wg sync.WaitGroup
			wg.Add(workerCount)
			for range workerCount {
				go func() {
					defer wg.Done()
					for idx := range jobs {
						if ctx.Err() != nil {
							return
						}
						results[idx] = inspectDir(frontier[idx])
					}
				}()
			}
		sendFrontier:
			for idx := range frontier {
				select {
				case <-ctx.Done():
					break sendFrontier
				case jobs <- idx:
				}
			}
			close(jobs)
			wg.Wait()
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
		}

		var nextFrontier []string
		for _, res := range results {
			if res.err != nil {
				return nil, nil, fmt.Errorf("failed to walk directory: %w", res.err)
			}
			if res.unreadable != nil {
				unreadable = append(unreadable, *res.unreadable)
				continue
			}
			if res.candidate != nil {
				candidates = append(candidates, *res.candidate)
				continue
			}
			nextFrontier = append(nextFrontier, res.subdirs...)
		}
		frontier = nextFrontier
	}

	sort.Slice(candidates, func(i, j int) bool {
		return utils.PathKey(candidates[i].path) < utils.PathKey(candidates[j].path)
	})
	sort.Slice(unreadable, func(i, j int) bool {
		return utils.PathKey(unreadable[i].Path) < utils.PathKey(unreadable[j].Path)
	})
	return candidates, unreadable, nil
}

func scanGlobalTreeWithHooks(
	ctx context.Context,
	baseDir string,
	mode globalScanMode,
) ([]worktreeCandidate, []UnreadablePath, error) {
	walkFn := walkGlobalWorktreePaths
	if walkFn == nil {
		walkFn = filepath.Walk
	}
	statFn := statGlobalWorktreeGit
	if statFn == nil {
		statFn = os.Stat
	}

	var candidates []worktreeCandidate
	var unreadable []UnreadablePath

	err := walkFn(baseDir, func(path string, info os.FileInfo, err error) error {
		if contextErr := ctx.Err(); contextErr != nil {
			return contextErr
		}
		if err != nil {
			if mode.rejectUnreadable() || path == baseDir {
				return err
			}
			if shared.IsBacklinkUnreadable(err) {
				unreadable = append(unreadable, UnreadablePath{Path: path, Reason: err.Error()})
				return nil
			}
			if mode.rejectMalformed() {
				return err
			}
			return nil // Skip errors and continue walking
		}

		if !info.IsDir() {
			return nil
		}

		// Skip .git and managed same-filesystem trash directories themselves
		if info.Name() == ".git" || isManagedTrashDir(path, info.Name()) {
			return filepath.SkipDir
		}

		gitPath := filepath.Join(path, ".git")
		gitInfo, err := statFn(gitPath)
		if err != nil {
			if mode.rejectMalformed() && os.IsNotExist(err) {
				_, linkErr := os.Lstat(gitPath)
				if linkErr == nil {
					return fmt.Errorf("inspect worktree metadata %s: %w", gitPath, err)
				}
				if !os.IsNotExist(linkErr) {
					if !mode.rejectUnreadable() && shared.IsBacklinkUnreadable(linkErr) {
						unreadable = append(unreadable, UnreadablePath{Path: path, Reason: linkErr.Error()})
						return filepath.SkipDir
					}
					return fmt.Errorf("inspect worktree metadata %s: %w", gitPath, linkErr)
				}
			}
			if !os.IsNotExist(err) {
				if mode.rejectUnreadable() {
					return fmt.Errorf("inspect worktree metadata %s: %w", gitPath, err)
				}
				if shared.IsBacklinkUnreadable(err) {
					unreadable = append(unreadable, UnreadablePath{Path: path, Reason: err.Error()})
					return filepath.SkipDir
				}
				if mode.rejectMalformed() {
					return fmt.Errorf("inspect worktree metadata %s: %w", gitPath, err)
				}
			}
			return nil // No .git entry, continue
		}

		if gitInfo.IsDir() {
			candidates = append(candidates, worktreeCandidate{path: path, gitDir: gitPath, isMain: true})
			return filepath.SkipDir
		}

		// When a test overrides hooks, preserve non-strict descent past
		// malformed or submodule .git files while still handling linked worktrees.
		outcome := probeGlobalLinkedWorktree(ctx, path, mode)
		if outcome.err != nil {
			return outcome.err
		}
		if outcome.unreadable != nil {
			unreadable = append(unreadable, *outcome.unreadable)
			return filepath.SkipDir
		}
		if outcome.candidate != nil {
			candidates = append(candidates, *outcome.candidate)
			return filepath.SkipDir
		}
		return nil
	})

	if err != nil {
		return nil, nil, fmt.Errorf("failed to walk directory: %w", err)
	}

	return candidates, unreadable, nil
}

func probeGlobalLinkedWorktree(ctx context.Context, path string, mode globalScanMode) struct {
	candidate  *worktreeCandidate
	unreadable *UnreadablePath
	err        error
} {
	type result = struct {
		candidate  *worktreeCandidate
		unreadable *UnreadablePath
		err        error
	}
	gitPath := filepath.Join(path, ".git")
	var (
		gitDir string
		err    error
	)
	if readGlobalWorktreeGit != nil {
		data, readErr := readGlobalWorktreeGit(gitPath)
		if readErr != nil {
			err = readErr
		} else {
			raw := strings.TrimSpace(string(data))
			if strings.HasPrefix(raw, "gitdir: ") {
				target := strings.TrimSpace(strings.TrimPrefix(raw, "gitdir: "))
				if target != "" && !strings.ContainsAny(target, "\r\n") {
					gitDir = target
				}
			}
		}
	} else {
		gitDir, err = shared.ReadWorktreeBacklink(ctx, path)
	}
	if err != nil {
		if mode.rejectUnreadable() {
			return result{err: fmt.Errorf("read linked worktree metadata %s: %w", gitPath, err)}
		}
		if shared.IsBacklinkUnreadable(err) {
			return result{unreadable: &UnreadablePath{
				Path:   path,
				Reason: shared.BacklinkUnreadableReason(err),
			}}
		}
		if mode.rejectMalformed() {
			return result{err: fmt.Errorf("read linked worktree metadata %s: %w", gitPath, err)}
		}
		return result{}
	}
	if gitDir == "" {
		if mode.rejectMalformed() {
			return result{err: fmt.Errorf("invalid linked worktree metadata %s", gitPath)}
		}
		return result{}
	}
	// Skip submodules — their gitdir points to .git/modules/...
	if isSubmoduleGitDir(gitDir) {
		return result{}
	}
	return result{candidate: &worktreeCandidate{path: path, gitDir: gitDir}}
}

// ErrNotWorktreeRoot reports a path inside a checkout but not at its root.
var ErrNotWorktreeRoot = errors.New("path is not a worktree root")

// DiscoverWorktree resolves one exact worktree root independently of the
// configured global base directory. Automation callers already holding a path
// from repository-local inventory can therefore establish that workspace even
// when the linked worktree lives elsewhere.
func DiscoverWorktree(path string, projects []models.Project) (*GlobalWorktreeEntry, error) {
	return DiscoverWorktreeContext(context.Background(), path, projects)
}

// DiscoverWorktreeContext is DiscoverWorktree with the caller's context.
func DiscoverWorktreeContext(ctx context.Context, path string, projects []models.Project) (*GlobalWorktreeEntry, error) {
	expanded, err := utils.ExpandExistingPath(path, utils.ExpandPath)
	if err != nil {
		return nil, fmt.Errorf("failed to expand worktree path: %w", err)
	}
	repositoryGit := git.NewWithContext(ctx, expanded)
	root, err := repositoryGit.GetRepositoryPath()
	if err != nil {
		return nil, fmt.Errorf("failed to find worktree root: %w", err)
	}
	if utils.PathKey(root) != utils.PathKey(expanded) {
		return nil, ErrNotWorktreeRoot
	}
	entry, err := extractWorktreeInfo(ctx, root, projects)
	if err != nil {
		return nil, err
	}
	if mainRoot, mainErr := repositoryGit.GetMainRepositoryPath(); mainErr == nil {
		entry.IsMain =
			utils.PathKey(mainRoot) == utils.PathKey(root)
	}
	return entry, nil
}

func extractWorktreeCandidates(
	ctx context.Context,
	candidates []worktreeCandidate,
	projects []models.Project,
	extract func(context.Context, string, []models.Project) (*GlobalWorktreeEntry, error),
) ([]*GlobalWorktreeEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return []*GlobalWorktreeEntry{}, nil
	}

	const maxWorkers = 16
	workerCount := min(len(candidates), maxWorkers)
	results := make([]*GlobalWorktreeEntry, len(candidates))
	jobs := make(chan int)
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				if ctx.Err() != nil {
					return
				}
				entry, err := extract(ctx, candidates[index].path, projects)
				if err != nil {
					continue
				}
				if candidates[index].isMain {
					entry.IsMain = true
				}
				results[index] = entry
			}
		}()
	}
sendCandidates:
	for index := range candidates {
		select {
		case <-ctx.Done():
			break sendCandidates
		case jobs <- index:
		}
	}
	close(jobs)
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entries := make([]*GlobalWorktreeEntry, 0, len(results))
	for _, entry := range results {
		if entry != nil {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// UnreadableRepositoryReason explains why Git failed with gitErr on a checkout
// whose repository still exists. It returns "" when the repository is gone, which
// kwt doctor reports as stale metadata.
func UnreadableRepositoryReason(ctx context.Context, path string, gitErr error) string {
	gitDir, err := shared.ReadWorktreeBacklink(ctx, path)
	if err == nil {
		if gitDir == "" {
			// A bare repository keeps its Git files in the folder itself.
			if info, statErr := os.Stat(filepath.Join(path, "objects")); statErr != nil || !info.IsDir() {
				return ""
			}
			gitDir = path
		}
		_, err = os.ReadFile(filepath.Join(gitDir, "HEAD"))
	}
	switch {
	case err == nil:
		return strings.TrimSpace(gitErr.Error())
	case shared.IsBacklinkUnreadable(err):
		return shared.BacklinkUnreadableReason(err)
	default:
		return ""
	}
}

func snapshotCandidateWorktrees(
	ctx context.Context,
	candidates []worktreeCandidate,
	unreadable []UnreadablePath,
	projects []models.Project,
	protectedNames []string,
) (map[string]snapshottedWorktree, error) {
	repositories := groupCandidates(candidates)
	snapshots, err := readCandidateRepositories(ctx, repositories, func(
		ctx context.Context, candidates []worktreeCandidate,
	) (map[string]snapshottedWorktree, error) {
		return snapshotRepository(ctx, candidates, projects, protectedNames)
	})
	if err != nil {
		return nil, err
	}

	// Best-effort read-only fallback: if an unreadable BaseDir path was not
	// matched by any repository already discovered in BaseDir, inspect configured
	// projects read-only (never initializing generations) so locked or broken
	// unrelated projects never fail healthy BaseDir results.
	unmatched := make(map[string]struct{})
	for _, u := range unreadable {
		key := utils.PathKey(u.Path)
		if _, ok := snapshots[key]; !ok {
			unmatched[key] = struct{}{}
		}
	}
	if len(unmatched) == 0 {
		return snapshots, nil
	}
	alreadyRead := make(map[string]struct{}, len(repositories))
	for _, repository := range repositories {
		alreadyRead[repository.key] = struct{}{}
	}
	found := make([]map[string]snapshottedWorktree, len(projects))
	forEachBounded(len(projects), maxRepositoryReads, func(index int) {
		projectPath := strings.TrimSpace(projects[index].Path)
		if projectPath == "" || ctx.Err() != nil {
			return
		}
		if err := ReadRepository(ctx, projectPath, func(ctx context.Context) error {
			g := git.NewForInventory(ctx, projectPath, protectedNames)
			commonDir, err := g.GetCommonDir()
			if err != nil {
				return err
			}
			if _, ok := alreadyRead[utils.PathKey(commonDir)]; ok {
				return nil
			}
			repo, err := g.WorktreeRepository(ctx, nil)
			if err != nil {
				return err
			}
			inventory, err := repo.Inspect(ctx)
			if err != nil {
				return err
			}
			identity := repositoryIdentity(g, projects)
			found[index] = make(map[string]snapshottedWorktree, len(inventory.Entries))
			for _, wt := range models.WorktreeModels(inventory.Entries) {
				found[index][utils.PathKey(wt.Path)] = snapshottedWorktree{worktree: wt, identity: identity}
			}
			return nil
		}); err != nil {
			found[index] = nil
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, worktrees := range found {
		for key, snapshot := range worktrees {
			if _, needed := unmatched[key]; needed {
				snapshots[key] = snapshot
				delete(unmatched, key)
			}
		}
	}
	return snapshots, nil
}

// snapshotRepository lists the repository of candidates once and explains the
// candidates that Git cannot read.
func snapshotRepository(
	ctx context.Context,
	candidates []worktreeCandidate,
	projects []models.Project,
	protectedNames []string,
) (map[string]snapshottedWorktree, error) {
	snapshots := make(map[string]snapshottedWorktree)
	listed := make(map[string]bool)
	// Candidates are grouped by the spelling of their Git directory, so the ones
	// that the first listing leaves out are stale or belong to another repository.
	for index, candidate := range candidates {
		if _, ok := snapshots[utils.PathKey(candidate.path)]; ok {
			continue
		}
		g := git.NewForInventory(ctx, candidate.path, protectedNames)
		if len(listed) > 0 {
			if commonDir, err := g.GetCommonDir(); err == nil && listed[utils.PathKey(commonDir)] {
				continue
			}
		}
		repo, err := g.WorktreeRepository(ctx, nil)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			if reason := UnreadableRepositoryReason(ctx, candidate.path, err); reason != "" {
				snapshots[utils.PathKey(candidate.path)] = unreadableSnapshot(candidate.path, reason)
			}
			continue
		}
		paths := make([]string, 0, len(candidates)-index)
		for _, unlisted := range candidates[index:] {
			paths = append(paths, unlisted.path)
		}
		entries, identities, err := ListRepository(ctx, repo, paths, projects, protectedNames)
		if err != nil {
			return nil, fmt.Errorf("snapshot repository %s: %w", candidate.path, err)
		}
		for _, entry := range entries {
			listed[utils.PathKey(entry.CommonDir)] = true
		}
		found := make(map[string]snapshottedWorktree, len(entries))
		for _, wt := range models.WorktreeModels(entries) {
			found[utils.PathKey(wt.Path)] = snapshottedWorktree{worktree: wt, identity: identities[0]}
		}
		for index, path := range paths {
			key := utils.PathKey(path)
			if snapshot, ok := found[key]; ok && !snapshot.worktree.Unreadable {
				snapshot.identity = identities[index]
				found[key] = snapshot
			}
		}
		maps.Copy(snapshots, found)
	}
	return snapshots, nil
}

// knownIdentityGit answers identity lookups from results that are already known.
type knownIdentityGit struct {
	*git.Git
	originURL string
	originErr error
	mainPath  string // "" asks Git
}

func (g knownIdentityGit) GetRepositoryURL() (string, error) { return g.originURL, g.originErr }

func (g knownIdentityGit) GetMainRepositoryPath() (string, error) {
	if g.mainPath != "" {
		return g.mainPath, nil
	}
	return g.Git.GetMainRepositoryPath()
}

// ListRepository lists repo and returns the identity of its checkout at each of
// paths. Git configuration can set a different origin for each worktree. The
// origins are read during the listing, because a slow repository would exceed
// its time limit if every Git call waited for the one before.
func ListRepository(
	ctx context.Context,
	repo *shared.Repository,
	paths []string,
	projects []models.Project,
	protectedNames []string,
) ([]shared.Entry, []CheckoutIdentity, error) {
	checkouts := make([]knownIdentityGit, len(paths))
	var origins sync.WaitGroup
	origins.Go(func() {
		forEachBounded(len(paths), maxIdentityReads, func(index int) {
			checkout := &checkouts[index]
			checkout.Git = git.NewForInventory(ctx, paths[index], protectedNames)
			checkout.originURL, checkout.originErr = checkout.Git.GetRepositoryURL()
		})
	})
	entries, err := repo.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	origins.Wait()
	if err != nil {
		return nil, nil, err
	}
	mainPath := ""
	for _, entry := range entries {
		if entry.IsMain {
			mainPath = utils.CanonicalPath(entry.Path)
		}
	}
	identities := make([]CheckoutIdentity, len(paths))
	forEachBounded(len(paths), maxIdentityReads, func(index int) {
		checkouts[index].mainPath = mainPath
		identities[index] = repositoryIdentity(checkouts[index], projects)
	})
	return entries, identities, nil
}

// extractWorktreeInfo extracts worktree information from a worktree directory.
func extractWorktreeInfo(ctx context.Context, worktreePath string, projects []models.Project) (*GlobalWorktreeEntry, error) {
	repositoryGit := git.NewWithContext(ctx, worktreePath)
	repo, err := repositoryGit.WorktreeRepository(ctx, nil)
	if err != nil {
		return nil, err
	}
	listed, err := repo.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	worktrees := models.WorktreeModels(listed)
	if err != nil {
		return nil, fmt.Errorf("failed to list repository worktrees: %w", err)
	}
	var snapshot *models.Worktree
	canonicalPath := utils.PathKey(worktreePath)
	for i := range worktrees {
		if utils.PathKey(worktrees[i].Path) == canonicalPath {
			snapshot = &worktrees[i]
			break
		}
	}
	if snapshot == nil {
		return nil, fmt.Errorf("worktree disappeared during discovery")
	}
	identity := repositoryIdentity(git.NewForInventory(ctx, worktreePath, nil), projects)
	return newGlobalWorktreeEntry(*snapshot, identity), nil
}

// CheckoutIdentity is the origin URL of a checkout and the identity of its
// repository, which is nil if it cannot be resolved.
type CheckoutIdentity struct {
	RepositoryURL  string
	RepositoryInfo *url.RepositoryInfo
}

// repositoryIdentity returns the identity of g's checkout.
func repositoryIdentity(g worktree.RepoIdentityGit, projects []models.Project) CheckoutIdentity {
	// The cached wrapper keeps the entry's recorded remote URL and the
	// resolver's own reads to one subprocess per call kind.
	cached := worktree.NewCachedIdentityGit(g)
	repositoryURL, err := cached.GetRepositoryURL()
	if err != nil {
		repositoryURL = ""
	}
	// Route through the single canonical resolver (with registered-identity
	// precedence) so a no-remote repository gets the same "local/..."
	// identity here as kwt list and project registration report, and a
	// registered project's canonical identity wins over a fork origin,
	// keeping the JSON surfaces joinable. The resolver returns nil info on
	// error; a worktree without resolvable identity still lists.
	info, _ := worktree.RepositoryInfoWithProjects(cached, projects)
	return CheckoutIdentity{RepositoryURL: repositoryURL, RepositoryInfo: info}
}

func newGlobalWorktreeEntry(
	snapshot models.Worktree, identity CheckoutIdentity,
) *GlobalWorktreeEntry {
	return &GlobalWorktreeEntry{
		RepositoryURL:    identity.RepositoryURL,
		RepositoryInfo:   identity.RepositoryInfo,
		Branch:           snapshot.Branch,
		Path:             snapshot.Path,
		CommitHash:       snapshot.CommitHash,
		IsMain:           snapshot.IsMain,
		CreatedAt:        snapshot.CreatedAt,
		Generation:       snapshot.Generation,
		Unreadable:       snapshot.Unreadable,
		UnreadableReason: snapshot.UnreadableReason,
	}
}

// getCurrentBranch gets the current branch name for a worktree.
func getCurrentBranch(worktreePath string) (string, error) {
	g := git.New(worktreePath)

	// Use git rev-parse to get the current branch
	output, err := g.RunCommand("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}

	branch := strings.TrimSpace(output)
	if branch == "HEAD" {
		// Detached HEAD state, try to get a more meaningful name
		return "HEAD", nil
	}

	return branch, nil
}

// getCurrentCommitHash gets the current commit hash for a worktree.
func getCurrentCommitHash(worktreePath string) (string, error) {
	g := git.New(worktreePath)

	output, err := g.RunCommand("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(output), nil
}

// isSubmoduleGitDir checks whether a gitdir path uses Git's standard submodule
// administrative layout. Only segments after the final .git directory are
// relevant; an ordinary repository may itself live below a directory named
// modules.
func isSubmoduleGitDir(gitDir string) bool {
	normalized := filepath.ToSlash(gitDir)
	segments := strings.Split(normalized, "/")
	gitIndex := -1
	for index, segment := range segments {
		if strings.EqualFold(segment, ".git") {
			gitIndex = index
		}
	}
	if gitIndex < 0 {
		return false
	}

	adminPath := segments[gitIndex+1:]
	if len(adminPath) >= 2 && strings.EqualFold(adminPath[0], "modules") {
		return true
	}
	return len(adminPath) >= 4 &&
		strings.EqualFold(adminPath[0], "worktrees") &&
		strings.EqualFold(adminPath[2], "modules")
}

// Model converts a discovered entry into a manifest Worktree, carrying the
// repository slug, session name, and creation time alongside the core
// worktree fields. Both identity fields stay empty when the repository could
// not be identified.
func (e *GlobalWorktreeEntry) Model() models.Worktree {
	m := models.Worktree{
		Path:             e.Path,
		Branch:           e.Branch,
		CommitHash:       e.CommitHash,
		IsMain:           e.IsMain,
		CreatedAt:        e.CreatedAt,
		Generation:       e.Generation,
		Unreadable:       e.Unreadable,
		UnreadableReason: e.UnreadableReason,
	}
	if e.RepositoryInfo != nil {
		m.Repository = e.RepositoryInfo.FullPath
		m.SessionName = tmux.WorkspaceSessionName(e.RepositoryInfo, e.Branch, e.Path)
	}
	return m
}

// ConvertToWorktreeModels converts GlobalWorktreeEntry to models.Worktree.
func ConvertToWorktreeModels(entries []*GlobalWorktreeEntry, showRepoName bool) []models.Worktree {
	worktrees := make([]models.Worktree, 0, len(entries))

	for _, entry := range entries {
		wt := entry.Model()
		if showRepoName && entry.RepositoryInfo != nil {
			// Use repository name from parsed URL info
			wt.Branch = fmt.Sprintf("%s:%s", entry.RepositoryInfo.Repository, entry.Branch)
		}
		worktrees = append(worktrees, wt)
	}

	return worktrees
}

// FilterGlobalWorktrees returns the worktrees a pattern names: first by
// worktree.ExactMatches, then by part of a branch, path or project name.
func FilterGlobalWorktrees(entries []*GlobalWorktreeEntry, pattern string) []*GlobalWorktreeEntry {
	matches, exactOnly := worktree.ExactMatches(entries, pattern, func(entry *GlobalWorktreeEntry) (string, string, string) {
		project := ""
		if entry.RepositoryInfo != nil {
			project = entry.RepositoryInfo.Repository
		}
		return project, entry.Branch, entry.Path
	})
	if exactOnly || len(matches) > 0 {
		return matches
	}

	pattern = strings.ToLower(pattern)
	for _, entry := range entries {
		branchLower := strings.ToLower(entry.Branch)
		var repoName string
		if entry.RepositoryInfo != nil {
			repoName = strings.ToLower(entry.RepositoryInfo.Repository)
		}

		// Match against branch name, path or repo name
		if strings.Contains(branchLower, pattern) ||
			strings.Contains(strings.ToLower(entry.Path), pattern) ||
			strings.Contains(repoName, pattern) {
			matches = append(matches, entry)
		}
	}

	return matches
}

// UniqueName returns the name to complete typed with: the branch or
// project:branch, whichever starts with typed and which FilterGlobalWorktrees
// resolves to entry alone. An ambiguous branch that starts with typed gives
// project:branch. The result is "" if there is no such name.
func UniqueName(entries []*GlobalWorktreeEntry, entry *GlobalWorktreeEntry, typed string) string {
	unique := func(name string) bool {
		matches := FilterGlobalWorktrees(entries, name)
		return len(matches) == 1 && matches[0] == entry
	}
	branchTyped := strings.HasPrefix(entry.Branch, typed)
	if entry.Branch != "" && branchTyped && unique(entry.Branch) {
		return entry.Branch
	}
	if entry.RepositoryInfo == nil {
		return ""
	}
	name := entry.RepositoryInfo.Repository + ":" + entry.Branch
	if (branchTyped || strings.HasPrefix(name, typed)) && unique(name) {
		return name
	}
	return ""
}

// isManagedTrashDir reports whether dirPath is a kwt-managed same-filesystem
// trash root (either <commonDir>/kwt-trash or a sibling .kwt-trash holding
// trashed checkout entries), avoiding hiding ordinary user directories or
// repositories that happen to share those names.
func isManagedTrashDir(dirPath, name string) bool {
	if name != "kwt-trash" && name != ".kwt-trash" {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dirPath, ".git")); err == nil {
		return false
	}
	if name == "kwt-trash" {
		parent := filepath.Dir(dirPath)
		if _, err := os.Lstat(filepath.Join(parent, "HEAD")); err != nil {
			return false
		}
		if info, err := os.Lstat(filepath.Join(parent, "objects")); err != nil || !info.IsDir() {
			return false
		}
		return true
	}
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sub := filepath.Join(dirPath, entry.Name())
		if info, err := os.Lstat(filepath.Join(sub, "checkout")); err == nil && info.IsDir() {
			return true
		}
		if info, err := os.Lstat(filepath.Join(sub, "gitdir")); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}
