// Package discovery provides filesystem-based global worktree discovery.
package discovery

import (
	"context"
	"errors"
	"fmt"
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

const fallbackProjectInspectTimeout = 5 * time.Second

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
	Endpoint         workspaceRuntime.Endpoint
	TmuxSessionLive  bool // Liveness from the same observation as TmuxEndpoint.
	TmuxResolved     bool // Inventory supplied endpoint and liveness; do not probe again.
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
	isMain           bool
	unreadable       bool
	unreadableReason string
}

type snapshottedWorktree struct {
	worktree models.Worktree
	execDir  string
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
			ctx context.Context,
			path string,
			projects []models.Project,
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
			identityDir := path
			if wt.Unreadable {
				identityDir = snapshot.execDir
			}
			return extractWorktreeInfoFromSnapshot(
				ctx,
				identityDir,
				projects,
				wt,
				protectedNames...,
			)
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
				return dirScanResult{candidate: &worktreeCandidate{path: dir, isMain: true}}
			}
			if probe.Target == "" {
				if mode.rejectMalformed() {
					return dirScanResult{err: fmt.Errorf("invalid linked worktree metadata %s", gitPath)}
				}
			} else if !isSubmoduleGitDir(probe.Target) {
				return dirScanResult{candidate: &worktreeCandidate{path: dir}}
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
			if !entry.IsDir() || entry.Name() == ".git" {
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

		// Skip .git directories themselves
		if info.Name() == ".git" {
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
			candidates = append(candidates, worktreeCandidate{path: path, isMain: true})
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
	return result{candidate: &worktreeCandidate{path: path}}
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
	expanded, err := utils.ExpandPath(path)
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
	// Deduplicate candidate repositories by their common Git directory and keep
	// a readable checkout directory for each so an unreadable main checkout (for
	// example in a .bare + main container) does not prevent snapshotting.
	repositories := make(map[string]string)
	snapshots := make(map[string]snapshottedWorktree)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g := git.NewForInventory(ctx, candidate.path, protectedNames)
		commonDir, err := g.GetCommonDir()
		if err != nil {
			if reason := UnreadableRepositoryReason(ctx, candidate.path, err); reason != "" {
				snapshots[utils.PathKey(candidate.path)] = snapshottedWorktree{worktree: models.Worktree{
					Path: candidate.path, Unreadable: true, UnreadableReason: reason,
				}}
			}
			continue
		}
		commonKey := utils.PathKey(commonDir)
		if _, exists := repositories[commonKey]; !exists || candidate.isMain {
			repositories[commonKey] = candidate.path
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	storeSnapshot := func(wt models.Worktree, execDir string) {
		snapshots[utils.PathKey(wt.Path)] = snapshottedWorktree{worktree: wt, execDir: execDir}
	}

	if len(repositories) > 0 {
		const maxWorkers = 16
		workerCount := min(len(repositories), maxWorkers)
		jobs := make(chan string)
		var snapshotsMu sync.Mutex
		var snapshotErrors []error
		var workers sync.WaitGroup
		workers.Add(workerCount)
		for range workerCount {
			go func() {
				defer workers.Done()
				for execDir := range jobs {
					if ctx.Err() != nil {
						return
					}
					repo, err := git.NewForInventory(ctx, execDir, protectedNames).WorktreeRepository(ctx, nil)
					var listed []shared.Entry
					if err == nil {
						listed, err = repo.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
					}
					worktrees := models.WorktreeModels(listed)
					if err != nil {
						snapshotsMu.Lock()
						snapshotErrors = append(
							snapshotErrors,
							fmt.Errorf("snapshot repository %s: %w", execDir, err),
						)
						snapshotsMu.Unlock()
						continue
					}
					snapshotsMu.Lock()
					for _, snapshot := range worktrees {
						storeSnapshot(snapshot, execDir)
					}
					snapshotsMu.Unlock()
				}
			}()
		}
	sendRepositories:
		for _, execDir := range repositories {
			select {
			case <-ctx.Done():
				break sendRepositories
			case jobs <- execDir:
			}
		}
		close(jobs)
		workers.Wait()
		if err := ctx.Err(); err != nil {
			for _, snapErr := range snapshotErrors {
				if _, ok := errors.AsType[*shared.LockWaitError](snapErr); ok {
					return nil, snapErr
				}
			}
			return nil, err
		}
		if len(snapshotErrors) > 0 {
			return snapshots, errors.Join(snapshotErrors...)
		}
	}

	// Best-effort read-only fallback: if an unreadable BaseDir path was not
	// matched by any repository already discovered in BaseDir, inspect configured
	// projects read-only (never initializing generations) under a short timeout
	// so locked or broken unrelated projects never fail healthy BaseDir results.
	unmatched := make(map[string]struct{})
	for _, u := range unreadable {
		key := utils.PathKey(u.Path)
		if _, ok := snapshots[key]; !ok {
			unmatched[key] = struct{}{}
		}
	}
	if len(unmatched) > 0 && len(projects) > 0 {
		for _, project := range projects {
			if len(unmatched) == 0 || ctx.Err() != nil {
				break
			}
			projectPath := strings.TrimSpace(project.Path)
			if projectPath == "" {
				continue
			}
			fallbackCtx, cancel := context.WithTimeout(ctx, fallbackProjectInspectTimeout)
			_, backlinkErr := shared.ReadWorktreeBacklink(fallbackCtx, projectPath)
			if backlinkErr != nil {
				cancel()
				continue
			}
			g := git.NewForInventory(fallbackCtx, projectPath, protectedNames)
			commonDir, err := g.GetCommonDir()
			if err != nil {
				cancel()
				continue
			}
			if _, alreadySnapshotted := repositories[utils.PathKey(commonDir)]; alreadySnapshotted {
				cancel()
				continue
			}
			repo, err := g.WorktreeRepository(fallbackCtx, nil)
			if err != nil {
				cancel()
				continue
			}
			inventory, err := repo.Inspect(fallbackCtx)
			cancel()
			if err != nil {
				continue
			}
			for _, wt := range models.WorktreeModels(inventory.Entries) {
				key := utils.PathKey(wt.Path)
				if _, needed := unmatched[key]; !needed {
					continue
				}
				storeSnapshot(wt, projectPath)
				delete(unmatched, key)
			}
		}
	}

	return snapshots, nil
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
	return extractWorktreeInfoFromSnapshot(ctx, worktreePath, projects, *snapshot)
}

func extractWorktreeInfoFromSnapshot(
	ctx context.Context,
	identityDir string,
	projects []models.Project,
	snapshot models.Worktree,
	protectedNames ...string,
) (*GlobalWorktreeEntry, error) {
	var (
		repoURL  string
		repoInfo *url.RepositoryInfo
	)
	if strings.TrimSpace(identityDir) != "" {
		// The cached wrapper keeps the entry's recorded remote URL and the
		// resolver's own reads to one subprocess per call kind.
		g := worktree.NewCachedIdentityGit(
			git.NewForInventory(ctx, identityDir, protectedNames),
		)
		if gotURL, err := g.GetRepositoryURL(); err == nil {
			repoURL = gotURL
		}
		// Route through the single canonical resolver (with registered-identity
		// precedence) so a no-remote repository gets the same "local/..."
		// identity here as kwt list and project registration report, and a
		// registered project's canonical identity wins over a fork origin,
		// keeping the JSON surfaces joinable. The resolver returns nil info on
		// error; a worktree without resolvable identity still lists.
		repoInfo, _ = worktree.RepositoryInfoWithProjects(g, projects)
	}

	return &GlobalWorktreeEntry{
		RepositoryURL:    repoURL,
		RepositoryInfo:   repoInfo,
		Branch:           snapshot.Branch,
		Path:             snapshot.Path,
		CommitHash:       snapshot.CommitHash,
		IsMain:           snapshot.IsMain,
		CreatedAt:        snapshot.CreatedAt,
		Generation:       snapshot.Generation,
		Unreadable:       snapshot.Unreadable,
		UnreadableReason: snapshot.UnreadableReason,
	}, nil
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
