package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/fslink"
)

const (
	defaultCheckoutProbeTimeout = 5 * time.Second
	maxCheckoutProbeWorkers     = 8
	maxInFlightProbes           = 32
)

type inFlightProbe struct {
	done   chan struct{}
	result checkoutProbe
}

type probeFlightTracker struct {
	mu       sync.Mutex
	inFlight map[string]*inFlightProbe
	slots    chan struct{}
}

func newProbeFlightTracker(limit int) *probeFlightTracker {
	return &probeFlightTracker{
		inFlight: make(map[string]*inFlightProbe),
		slots:    make(chan struct{}, limit),
	}
}

var defaultProbeTracker = newProbeFlightTracker(maxInFlightProbes)

type adminRegistration struct {
	adminDir               string
	registeredWorktreePath string
}

type generationSnapshot struct {
	value  string
	status GenerationStatus
}

type adminSnapshot struct {
	commonDir       string
	commonDirKey    string
	worktreesDirKey string
	adminDirs       map[string]struct{}
	generations     map[string]generationSnapshot
	entries         []adminRegistration
	err             error
}

type checkoutProbe struct {
	exists            bool
	modTime           time.Time
	comparableKey     string
	dotGitTarget      string
	dotGitIsDir       bool
	dotGitTargetIsDir bool
	dotGitTargetKey   string
	unreadable        bool
	reason            string
	err               error
}

type registrationIndex struct {
	commonDir       string
	commonDirKey    string
	worktreesDirKey string
	adminDirs       map[string]struct{}
	byPath          map[string][]string
	err             error
}

func (r *Repository) checkoutProbeTimeout() time.Duration {
	if r != nil && r.probeTimeout > 0 {
		return r.probeTimeout
	}
	return defaultCheckoutProbeTimeout
}

func (r *Repository) backlinkReader() func(string) (string, bool, error) {
	if r != nil && r.readBacklink != nil {
		return r.readBacklink
	}
	return readWorktreeBacklinkDirect
}

func (r *Repository) snapshotAdminRegistrations() adminSnapshot {
	worktreesDir := filepath.Join(r.commonDir, "worktrees")
	commonGen, commonGenStatus := inspectGeneration(r.commonDir)
	snap := adminSnapshot{
		commonDir:       r.commonDir,
		commonDirKey:    pathKey(r.commonDir),
		worktreesDirKey: pathKey(worktreesDir),
		adminDirs:       make(map[string]struct{}),
		generations: map[string]generationSnapshot{
			r.commonDir: {value: commonGen, status: commonGenStatus},
		},
	}
	entries, readDirErr := os.ReadDir(worktreesDir)
	if readDirErr != nil {
		if !os.IsNotExist(readDirErr) {
			snap.err = fmt.Errorf("resolve worktree Git directory: %w", readDirErr)
		}
		return snap
	}
	for _, entry := range entries {
		// A stray file cannot be a registration; Git's own prune removes it.
		if !entry.IsDir() {
			continue
		}
		adminDir := filepath.Join(worktreesDir, entry.Name())
		registeredWorktreePath, ok, err := readWorktreeAdminBacklink(adminDir)
		if err != nil {
			snap.err = fmt.Errorf(
				"resolve worktree Git directory: incomplete administrative inventory: %w",
				err,
			)
			return snap
		}
		snap.adminDirs[pathKey(adminDir)] = struct{}{}
		gen, genStatus := inspectGeneration(adminDir)
		snap.generations[adminDir] = generationSnapshot{value: gen, status: genStatus}
		if !ok {
			continue
		}
		snap.entries = append(snap.entries, adminRegistration{
			adminDir:               adminDir,
			registeredWorktreePath: registeredWorktreePath,
		})
	}
	return snap
}

func (r *Repository) checkoutProbeTracker() *probeFlightTracker {
	if r != nil && r.probeTracker != nil {
		return r.probeTracker
	}
	return defaultProbeTracker
}

func (r *Repository) probeCheckout(ctx context.Context, path string) (checkoutProbe, error) {
	return r.checkoutProbeTracker().probe(ctx, path, r.checkoutProbeTimeout(), r.backlinkReader())
}

func (t *probeFlightTracker) probe(
	ctx context.Context,
	path string,
	timeout time.Duration,
	reader func(string) (string, bool, error),
) (checkoutProbe, error) {
	if err := ctx.Err(); err != nil {
		return checkoutProbe{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	key := lexicalPathKey(path)
	t.mu.Lock()
	flight := t.inFlight[key]
	t.mu.Unlock()

	if flight == nil {
		// Acquire a global concurrency slot before spawning a blocking syscall
		// goroutine so persistent stalls cannot accumulate unbounded threads.
		select {
		case t.slots <- struct{}{}:
			t.mu.Lock()
			if existing := t.inFlight[key]; existing != nil {
				flight = existing
				t.mu.Unlock()
				<-t.slots
			} else {
				flight = &inFlightProbe{done: make(chan struct{})}
				t.inFlight[key] = flight
				t.mu.Unlock()
				go func() {
					defer func() {
						t.mu.Lock()
						delete(t.inFlight, key)
						t.mu.Unlock()
						<-t.slots
						close(flight.done)
					}()
					flight.result = probeCheckoutDirect(path, reader)
				}()
			}
		case <-ctx.Done():
			return checkoutProbe{}, ctx.Err()
		case <-timer.C:
			timeoutErr := fmt.Errorf("inspect worktree backlink: timed out after %s", timeout)
			return checkoutProbe{
				comparableKey: key,
				unreadable:    true,
				reason:        timeoutErr.Error(),
				err:           timeoutErr,
			}, nil
		}
	}

	select {
	case <-flight.done:
		return flight.result, nil
	case <-ctx.Done():
		return checkoutProbe{}, ctx.Err()
	case <-timer.C:
		timeoutErr := fmt.Errorf("inspect worktree backlink: timed out after %s", timeout)
		return checkoutProbe{
			comparableKey: key,
			unreadable:    true,
			reason:        timeoutErr.Error(),
			err:           timeoutErr,
		}, nil
	}
}

func probeCheckoutDirect(path string, reader func(string) (string, bool, error)) checkoutProbe {
	info, statErr := os.Stat(path)
	if os.IsNotExist(statErr) {
		return checkoutProbe{
			exists:        false,
			comparableKey: pathKey(filepath.Join(pathKey(filepath.Dir(path)), filepath.Base(path))),
		}
	}
	if statErr != nil {
		return checkoutProbe{
			comparableKey: lexicalPathKey(path),
			unreadable:    true,
			reason:        statErr.Error(),
			err:           statErr,
		}
	}
	probe := checkoutProbe{
		exists:        true,
		modTime:       info.ModTime(),
		comparableKey: pathKey(path),
	}
	target, isDir, backlinkErr := reader(path)
	if backlinkErr != nil {
		probe.exists = false
		probe.unreadable = true
		probe.reason = fmt.Sprintf("inspect worktree backlink: %v", backlinkErr)
		probe.err = backlinkErr
		return probe
	}
	probe.dotGitTarget = target
	probe.dotGitIsDir = isDir
	if isDir && target != "" {
		probe.dotGitTargetKey = pathKey(target)
	} else if !isDir && target != "" {
		if gitDirInfo, err := os.Stat(target); err == nil && gitDirInfo.IsDir() {
			probe.dotGitTargetIsDir = true
			probe.dotGitTargetKey = pathKey(target)
		}
	}
	return probe
}

func (r *Repository) probeCheckouts(ctx context.Context, paths []string) (map[string]checkoutProbe, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unique := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		unique = append(unique, path)
	}
	results := make(map[string]checkoutProbe, len(unique))
	if len(unique) == 0 {
		return results, nil
	}
	probed := make([]checkoutProbe, len(unique))
	jobs := make(chan int, len(unique))
	for index := range unique {
		jobs <- index
	}
	close(jobs)
	workerCount := min(len(unique), maxCheckoutProbeWorkers)
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				if ctx.Err() != nil {
					return
				}
				probe, err := r.probeCheckout(ctx, unique[index])
				if err != nil {
					return
				}
				probed[index] = probe
			}
		}()
	}
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for index, path := range unique {
		results[path] = probed[index]
	}
	return results, nil
}

func buildRegistrationIndexFromProbes(snap adminSnapshot, probes map[string]checkoutProbe) *registrationIndex {
	idx := &registrationIndex{
		commonDir:       snap.commonDir,
		commonDirKey:    snap.commonDirKey,
		worktreesDirKey: snap.worktreesDirKey,
		adminDirs:       snap.adminDirs,
		byPath:          make(map[string][]string, len(snap.entries)),
		err:             snap.err,
	}
	for _, entry := range snap.entries {
		key := lexicalPathKey(entry.registeredWorktreePath)
		if probe, ok := probes[entry.registeredWorktreePath]; ok && probe.comparableKey != "" {
			key = probe.comparableKey
		}
		idx.byPath[key] = append(idx.byPath[key], entry.adminDir)
	}
	return idx
}

func (idx *registrationIndex) resolveWithProbe(path string, probe checkoutProbe) (string, error) {
	directCommonClaim := false
	pointsOutsideCommon := false
	if !probe.unreadable && probe.dotGitTarget != "" {
		if probe.dotGitIsDir {
			if probe.dotGitTargetKey == idx.commonDirKey {
				directCommonClaim = true
			} else {
				return "", fmt.Errorf(
					"resolve worktree Git directory for %s: %w",
					path, ErrWorktreeRepositoryMismatch,
				)
			}
		} else if probe.dotGitTargetIsDir {
			gitDirKey := probe.dotGitTargetKey
			if gitDirKey == idx.commonDirKey {
				directCommonClaim = true
			} else if pathKey(filepath.Dir(probe.dotGitTarget)) != idx.worktreesDirKey {
				pointsOutsideCommon = true
			} else if _, indexed := idx.adminDirs[gitDirKey]; !indexed {
				if _, _, matchErr := readWorktreeAdminBacklink(probe.dotGitTarget); matchErr != nil {
					return "", fmt.Errorf(
						"resolve worktree Git directory: incomplete administrative inventory: %w",
						matchErr,
					)
				}
			}
		}
	}
	if pointsOutsideCommon {
		return "", fmt.Errorf(
			"resolve worktree Git directory for %s: %w",
			path, ErrWorktreeRepositoryMismatch,
		)
	}
	if idx.err != nil {
		return "", idx.err
	}

	matches := idx.byPath[probe.comparableKey]
	if directCommonClaim {
		if len(matches) != 0 {
			return "", fmt.Errorf(
				"resolve worktree Git directory: multiple Git directory claims map to %s",
				path,
			)
		}
		return idx.commonDir, nil
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf(
			"resolve worktree Git directory: multiple administrative directories map to %s",
			path,
		)
	}
	return "", fmt.Errorf(
		"resolve worktree Git directory: %w",
		ErrWorktreeNotFound,
	)
}

func (r *Repository) registration(path string) (string, error) {
	commonDir := r.commonDir
	commonDirKey := pathKey(commonDir)
	worktreesDirKey := pathKey(filepath.Join(commonDir, "worktrees"))
	targetKey := comparableWorktreePath(path)

	dotGitPath := filepath.Join(path, ".git")
	directCommonClaim := false
	pointsOutsideCommon := false
	info, err := os.Stat(dotGitPath)
	if err == nil {
		if info.IsDir() {
			if pathKey(dotGitPath) == commonDirKey {
				directCommonClaim = true
			} else {
				return "", fmt.Errorf(
					"resolve worktree Git directory for %s: %w",
					path, ErrWorktreeRepositoryMismatch,
				)
			}
		} else {
			data, readErr := fslink.ReadFile(dotGitPath)
			if readErr == nil {
				gitDir := strings.TrimSpace(string(data))
				if strings.HasPrefix(gitDir, "gitdir: ") {
					gitDir = strings.TrimSpace(
						strings.TrimPrefix(gitDir, "gitdir: "),
					)
					if !filepath.IsAbs(gitDir) {
						gitDir = filepath.Join(path, gitDir)
					}
					gitDir = filepath.Clean(gitDir)
					if gitDirInfo, statErr := os.Stat(gitDir); statErr == nil &&
						gitDirInfo.IsDir() {
						if pathKey(gitDir) == commonDirKey {
							directCommonClaim = true
						} else {
							matchesPath, matchErr := worktreeAdminDirMatchesPathKey(
								gitDir, worktreesDirKey, targetKey,
							)
							if matchErr != nil {
								return "", fmt.Errorf(
									"resolve worktree Git directory: incomplete administrative inventory: %w",
									matchErr,
								)
							}
							if !matchesPath {
								pointsOutsideCommon = pathKey(filepath.Dir(gitDir)) !=
									worktreesDirKey
							}
						}
					}
				}
			}
		}
	}
	if pointsOutsideCommon {
		return "", fmt.Errorf(
			"resolve worktree Git directory for %s: %w",
			path, ErrWorktreeRepositoryMismatch,
		)
	}

	matches, err := r.linkedRegistrations(path)
	if err != nil {
		return "", err
	}
	if directCommonClaim {
		if len(matches) != 0 {
			return "", fmt.Errorf(
				"resolve worktree Git directory: multiple Git directory claims map to %s",
				path,
			)
		}
		return commonDir, nil
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf(
			"resolve worktree Git directory: multiple administrative directories map to %s",
			path,
		)
	}
	return "", fmt.Errorf(
		"resolve worktree Git directory: %w",
		ErrWorktreeNotFound,
	)
}

func (r *Repository) stat(path string) (os.FileInfo, error) {
	if r != nil && r.statPath != nil {
		return r.statPath(path)
	}
	return os.Stat(path)
}

func (r *Repository) comparablePath(path string) string {
	if _, err := r.stat(path); err == nil {
		return pathKey(path)
	}
	return pathKey(filepath.Join(pathKey(filepath.Dir(path)), filepath.Base(path)))
}

func (r *Repository) linkedRegistrations(path string) ([]string, error) {
	entries, readDirErr := os.ReadDir(filepath.Join(r.commonDir, "worktrees"))
	if readDirErr != nil && !os.IsNotExist(readDirErr) {
		return nil, fmt.Errorf("resolve worktree Git directory: %w", readDirErr)
	}
	targetKey := r.comparablePath(path)
	matches := make([]string, 0, 1)
	for _, entry := range entries {
		// A stray file cannot be a registration; Git's own prune removes it.
		if !entry.IsDir() {
			continue
		}
		adminDir := filepath.Join(r.commonDir, "worktrees", entry.Name())
		registeredWorktreePath, ok, matchErr := readWorktreeAdminBacklink(adminDir)
		if matchErr != nil {
			return nil, fmt.Errorf(
				"resolve worktree Git directory: incomplete administrative inventory: %w",
				matchErr,
			)
		}
		if ok && r.comparablePath(registeredWorktreePath) == targetKey {
			matches = append(matches, adminDir)
		}
	}
	return matches, nil
}

func worktreeAdminDirMatchesPathKey(
	adminDir string,
	worktreesDirKey string,
	targetKey string,
) (bool, error) {
	if pathKey(filepath.Dir(adminDir)) != worktreesDirKey {
		return false, nil
	}
	registeredWorktreePath, ok, err := readWorktreeAdminBacklink(adminDir)
	if err != nil || !ok {
		return false, err
	}
	return comparableWorktreePath(registeredWorktreePath) == targetKey, nil
}

func readWorktreeAdminBacklink(adminDir string) (string, bool, error) {
	gitDirPath := filepath.Join(adminDir, "gitdir")
	gitDirFile, err := fslink.ReadFile(gitDirPath)
	// A registration without a backlink names no checkout, for example after
	// a crash interrupted git worktree add. Git prunes it; it matches no path.
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read administrative backlink %s: %w", gitDirPath, err)
	}
	registeredDotGit := strings.TrimSpace(string(gitDirFile))
	if registeredDotGit == "" {
		return "", false, nil
	}
	if !filepath.IsAbs(registeredDotGit) {
		registeredDotGit = filepath.Join(adminDir, registeredDotGit)
	}
	if filepath.Base(registeredDotGit) != ".git" {
		return "", false, fmt.Errorf(
			"administrative backlink %s does not identify a worktree .git file",
			gitDirPath,
		)
	}
	return filepath.Dir(registeredDotGit), true, nil
}

// lexicalPathKey normalizes a path without performing filesystem calls, so a
// stalled or unreadable path still compares consistently against Git metadata.
func lexicalPathKey(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	}
	return path
}

// pathKey preserves the existing inventory identity comparison; lock recipes
// deliberately resolve paths separately.
func pathKey(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	}
	return path
}

func comparableWorktreePath(path string) string {
	if _, err := os.Stat(path); err == nil {
		return pathKey(path)
	}
	return pathKey(filepath.Join(pathKey(filepath.Dir(path)), filepath.Base(path)))
}

// ReadWorktreeBacklink reads the direct .git claim without consulting Git.
// The filesystem read is deduplicated and bounded so a stalled path cannot
// block indefinitely or accumulate goroutines across repeated callers.
func ReadWorktreeBacklink(ctx context.Context, path string) (string, error) {
	probe, err := defaultProbeTracker.probe(ctx, path, defaultCheckoutProbeTimeout, readWorktreeBacklinkDirect)
	if err != nil {
		return "", err
	}
	if probe.unreadable {
		if probe.err != nil {
			return "", probe.err
		}
		return "", errors.New(probe.reason)
	}
	return probe.dotGitTarget, nil
}

func readWorktreeBacklinkDirect(path string) (string, bool, error) {
	dotGit := filepath.Join(path, ".git")
	info, err := os.Stat(dotGit)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.IsDir() {
		return filepath.Clean(dotGit), true, nil
	}
	data, err := fslink.ReadFile(dotGit)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	target := strings.TrimSpace(string(data))
	if !strings.HasPrefix(target, "gitdir: ") {
		return "", false, nil
	}
	target = strings.TrimSpace(strings.TrimPrefix(target, "gitdir: "))
	if !filepath.IsAbs(target) {
		target = filepath.Join(path, target)
	}
	return filepath.Clean(target), false, nil
}
