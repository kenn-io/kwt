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
	// DefaultBacklinkProbeTimeout bounds a single checkout .git stat/read so
	// an inaccessible or hung checkout cannot stall inventory or hold locks.
	DefaultBacklinkProbeTimeout = 5 * time.Second

	defaultProbeActiveSlots = 32
	defaultMaxStalledProbes = 256
)

// ErrBacklinkProbeTimeout reports that probing a worktree checkout timed out.
var ErrBacklinkProbeTimeout = errors.New("timed out probing worktree backlink")

// BacklinkUnreadableError reports that a worktree checkout or its .git backlink
// could not be read due to permissions, I/O failure, or a probe timeout.
type BacklinkUnreadableError struct {
	Path   string
	Reason string
	Err    error
}

func (e *BacklinkUnreadableError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("worktree %s is unreadable: %s", e.Path, e.Reason)
	}
	if e.Err != nil {
		return fmt.Sprintf("worktree %s is unreadable: %v", e.Path, e.Err)
	}
	return fmt.Sprintf("worktree %s is unreadable", e.Path)
}

func (e *BacklinkUnreadableError) Unwrap() error { return e.Err }

// IsBacklinkUnreadable reports whether err indicates an unreadable or timed-out
// checkout backlink probe.
func IsBacklinkUnreadable(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*BacklinkUnreadableError](err); ok {
		return true
	}
	return isUnreadableProbeError(err)
}

// BacklinkUnreadableReason extracts a concise human-readable reason from an
// unreadable backlink error.
func BacklinkUnreadableReason(err error) string {
	if err == nil {
		return ""
	}
	if unreadable, ok := errors.AsType[*BacklinkUnreadableError](err); ok && unreadable.Reason != "" {
		return unreadable.Reason
	}
	return err.Error()
}

type checkoutProbe struct {
	path                  string
	exists                bool
	modTime               time.Time
	comparableKey         string
	dotGitExists          bool
	dotGitIsDir           bool
	dotGitDanglingLink    bool
	dotGitTarget          string
	dotGitTargetIsDir     bool
	dotGitTargetKey       string
	dotGitTargetParentKey string
	unreadable            bool
	unreadableReason      string
	unreadableErr         error
	err                   error
}

// DotGitProbe describes the bounded inspection result of a single candidate
// directory's .git metadata.
type DotGitProbe struct {
	Exists           bool
	IsDir            bool
	DanglingLink     bool
	Target           string
	Unreadable       bool
	UnreadableReason string
	UnreadableErr    error
	Err              error
}

// LexicalPathKey normalizes a path without touching the filesystem so callers
// can safely key or match paths that are known unreadable or may stall.
func LexicalPathKey(path string) string {
	return lexicalProbeKey(path)
}

// ProbeWorktreeDotGit inspects path and path/.git under the shared bounded
// probe tracker without holding any repository lock.
func ProbeWorktreeDotGit(ctx context.Context, path string) (DotGitProbe, error) {
	res, err := defaultProbeTracker.probe(ctx, path, DefaultBacklinkProbeTimeout)
	if err != nil {
		return DotGitProbe{}, err
	}
	return DotGitProbe{
		Exists:           res.dotGitExists,
		IsDir:            res.dotGitIsDir,
		DanglingLink:     res.dotGitDanglingLink,
		Target:           res.dotGitTarget,
		Unreadable:       res.unreadable,
		UnreadableReason: res.unreadableReason,
		UnreadableErr:    res.unreadableErr,
		Err:              res.err,
	}, nil
}

var (
	readDirMu       sync.Mutex
	readDirInFlight = make(map[string]*readDirFlight)
)

type readDirFlight struct {
	done      chan struct{}
	startedAt time.Time
	entries   []os.DirEntry
	err       error
}

// ReadDirBounded reads directory entries under DefaultBacklinkProbeTimeout so
// a hung mount or inaccessible directory cannot stall global discovery. Repeat
// calls against an already-stalled directory fast-fail immediately without
// spawning additional goroutines.
func ReadDirBounded(ctx context.Context, dir string) ([]os.DirEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := lexicalProbeKey(dir)
	readDirMu.Lock()
	if flight := readDirInFlight[key]; flight != nil {
		elapsed := time.Since(flight.startedAt)
		readDirMu.Unlock()
		if elapsed >= DefaultBacklinkProbeTimeout {
			return nil, readDirTimeoutError(dir)
		}
		return waitForReadDirFlight(ctx, dir, flight, DefaultBacklinkProbeTimeout-elapsed)
	}
	flight := &readDirFlight{done: make(chan struct{}), startedAt: time.Now()}
	readDirInFlight[key] = flight
	readDirMu.Unlock()

	go func() {
		entries, err := os.ReadDir(dir)
		readDirMu.Lock()
		flight.entries = entries
		flight.err = err
		if readDirInFlight[key] == flight {
			delete(readDirInFlight, key)
		}
		readDirMu.Unlock()
		close(flight.done)
	}()

	return waitForReadDirFlight(ctx, dir, flight, DefaultBacklinkProbeTimeout)
}

func waitForReadDirFlight(ctx context.Context, dir string, flight *readDirFlight, wait time.Duration) ([]os.DirEntry, error) {
	if wait <= 0 {
		return nil, readDirTimeoutError(dir)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.entries, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, readDirTimeoutError(dir)
	}
}

func readDirTimeoutError(dir string) error {
	reason := fmt.Sprintf("timed out after %s reading directory", DefaultBacklinkProbeTimeout)
	return &BacklinkUnreadableError{
		Path:   dir,
		Reason: reason,
		Err:    fmt.Errorf("%w: %s", ErrBacklinkProbeTimeout, reason),
	}
}

type probeFlight struct {
	done      chan struct{}
	startedAt time.Time
	stalled   bool
	completed bool
	result    checkoutProbe
}

type probeFlightTracker struct {
	activeSem  chan struct{}
	maxStalled int
	run        func(string) checkoutProbe

	mu       sync.Mutex
	inFlight map[string]*probeFlight
	stalled  int
}

var defaultProbeTracker = newProbeFlightTracker(
	defaultProbeActiveSlots,
	defaultMaxStalledProbes,
	doProbeCheckout,
)

func newProbeFlightTracker(activeSlots, maxStalled int, run func(string) checkoutProbe) *probeFlightTracker {
	if activeSlots < 1 {
		activeSlots = defaultProbeActiveSlots
	}
	if maxStalled < 1 {
		maxStalled = defaultMaxStalledProbes
	}
	if run == nil {
		run = doProbeCheckout
	}
	return &probeFlightTracker{
		activeSem:  make(chan struct{}, activeSlots),
		maxStalled: maxStalled,
		run:        run,
		inFlight:   make(map[string]*probeFlight),
	}
}

func (t *probeFlightTracker) probe(ctx context.Context, path string, timeout time.Duration) (checkoutProbe, error) {
	if err := ctx.Err(); err != nil {
		return checkoutProbe{}, err
	}
	if timeout <= 0 {
		timeout = DefaultBacklinkProbeTimeout
	}
	key := lexicalProbeKey(path)

	// Fast-path: check if a probe for this path is already in flight.
	t.mu.Lock()
	if flight := t.inFlight[key]; flight != nil {
		elapsed := time.Since(flight.startedAt)
		if flight.stalled || elapsed >= timeout {
			t.mu.Unlock()
			return timedOutProbe(path, key, timeout), nil
		}
		t.mu.Unlock()
		return waitForProbeFlight(ctx, path, key, flight, timeout-elapsed, nil)
	}
	if t.stalled >= t.maxStalled {
		t.mu.Unlock()
		reason := fmt.Sprintf("probe limit reached (%d stalled checkouts)", t.maxStalled)
		return checkoutProbe{
			path:             path,
			comparableKey:    key,
			unreadable:       true,
			unreadableReason: reason,
			unreadableErr:    fmt.Errorf("%w: %s", ErrBacklinkProbeTimeout, reason),
		}, nil
	}
	t.mu.Unlock()

	// Acquire an active slot before starting a new goroutine. Stalled flights
	// release their active slot on timeout, so healthy paths do not starve.
	slotTimer := time.NewTimer(timeout)
	select {
	case t.activeSem <- struct{}{}:
		slotTimer.Stop()
	case <-ctx.Done():
		slotTimer.Stop()
		return checkoutProbe{}, ctx.Err()
	case <-slotTimer.C:
		return timedOutProbe(path, key, timeout), nil
	}

	var releaseSlot sync.Once
	releaseActive := func() {
		releaseSlot.Do(func() { <-t.activeSem })
	}

	// Re-check inFlight after acquiring the slot so at most one probe runs per path.
	t.mu.Lock()
	if flight := t.inFlight[key]; flight != nil {
		elapsed := time.Since(flight.startedAt)
		stalled := flight.stalled
		t.mu.Unlock()
		releaseActive()
		if stalled || elapsed >= timeout {
			return timedOutProbe(path, key, timeout), nil
		}
		return waitForProbeFlight(ctx, path, key, flight, timeout-elapsed, nil)
	}
	if t.stalled >= t.maxStalled {
		t.mu.Unlock()
		releaseActive()
		reason := fmt.Sprintf("probe limit reached (%d stalled checkouts)", t.maxStalled)
		return checkoutProbe{
			path:             path,
			comparableKey:    key,
			unreadable:       true,
			unreadableReason: reason,
			unreadableErr:    fmt.Errorf("%w: %s", ErrBacklinkProbeTimeout, reason),
		}, nil
	}
	flight := &probeFlight{
		done:      make(chan struct{}),
		startedAt: time.Now(),
	}
	t.inFlight[key] = flight
	t.mu.Unlock()

	markStalled := func() {
		t.mu.Lock()
		if !flight.completed && !flight.stalled {
			flight.stalled = true
			t.stalled++
		}
		t.mu.Unlock()
		releaseActive()
	}

	watchdog := time.AfterFunc(timeout, markStalled)
	go func() {
		result := t.run(path)
		watchdog.Stop()
		t.mu.Lock()
		flight.result = result
		flight.completed = true
		if t.inFlight[key] == flight {
			delete(t.inFlight, key)
		}
		if flight.stalled {
			t.stalled--
		}
		t.mu.Unlock()
		releaseActive()
		close(flight.done)
	}()

	return waitForProbeFlight(ctx, path, key, flight, timeout, markStalled)
}

func waitForProbeFlight(
	ctx context.Context,
	path, key string,
	flight *probeFlight,
	wait time.Duration,
	onTimeout func(),
) (checkoutProbe, error) {
	if wait <= 0 {
		if onTimeout != nil {
			onTimeout()
		}
		return timedOutProbe(path, key, wait), nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.result, nil
	case <-ctx.Done():
		return checkoutProbe{}, ctx.Err()
	case <-timer.C:
		if onTimeout != nil {
			onTimeout()
		}
		return timedOutProbe(path, key, wait), nil
	}
}

func timedOutProbe(path, key string, timeout time.Duration) checkoutProbe {
	reason := fmt.Sprintf("timed out after %s inspecting checkout", timeout.Round(time.Millisecond))
	if timeout <= 0 {
		reason = "timed out inspecting checkout"
	}
	return checkoutProbe{
		path:             path,
		comparableKey:    key,
		unreadable:       true,
		unreadableReason: reason,
		unreadableErr:    fmt.Errorf("%w: %s", ErrBacklinkProbeTimeout, reason),
	}
}

func (t *probeFlightTracker) probeAll(ctx context.Context, paths []string, timeout time.Duration) (map[string]checkoutProbe, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unique := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		key := lexicalProbeKey(path)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, path)
	}
	results := make(map[string]checkoutProbe, len(unique))
	if len(unique) == 0 {
		return results, nil
	}
	if len(unique) == 1 {
		res, err := t.probe(ctx, unique[0], timeout)
		if err != nil {
			return nil, err
		}
		results[lexicalProbeKey(unique[0])] = res
		return results, nil
	}

	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	for _, path := range unique {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			res, err := t.probe(ctx, target, timeout)
			mu.Lock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
			} else {
				results[lexicalProbeKey(target)] = res
			}
			mu.Unlock()
		}(path)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return results, nil
}

func doProbeCheckout(path string) checkoutProbe {
	key := lexicalProbeKey(path)
	info, statErr := os.Stat(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return checkoutProbe{
				path:          path,
				exists:        false,
				comparableKey: comparableWorktreePath(path),
			}
		}
		if isUnreadableProbeError(statErr) {
			return checkoutProbe{
				path:             path,
				comparableKey:    key,
				unreadable:       true,
				unreadableReason: statErr.Error(),
				unreadableErr:    statErr,
			}
		}
		return checkoutProbe{path: path, comparableKey: key, err: statErr}
	}

	result := checkoutProbe{
		path:          path,
		exists:        true,
		modTime:       info.ModTime(),
		comparableKey: pathKey(path),
	}

	dotGit := filepath.Join(path, ".git")
	dotGitInfo, dotGitErr := os.Stat(dotGit)
	if dotGitErr != nil {
		if os.IsNotExist(dotGitErr) {
			if _, linkErr := os.Lstat(dotGit); linkErr == nil {
				result.dotGitDanglingLink = true
			} else if !os.IsNotExist(linkErr) {
				if isUnreadableProbeError(linkErr) {
					result.unreadable = true
					result.unreadableReason = linkErr.Error()
					result.unreadableErr = linkErr
				} else {
					result.err = linkErr
				}
			}
			return result
		}
		if isUnreadableProbeError(dotGitErr) {
			result.unreadable = true
			result.unreadableReason = dotGitErr.Error()
			result.unreadableErr = dotGitErr
			return result
		}
		result.err = dotGitErr
		return result
	}

	result.dotGitExists = true
	if dotGitInfo.IsDir() {
		result.dotGitIsDir = true
		result.dotGitTarget = filepath.Clean(dotGit)
		result.dotGitTargetIsDir = true
		result.dotGitTargetKey = pathKey(result.dotGitTarget)
		return result
	}

	data, readErr := fslink.ReadFile(dotGit)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			result.dotGitExists = false
			return result
		}
		if isUnreadableProbeError(readErr) {
			result.unreadable = true
			result.unreadableReason = readErr.Error()
			result.unreadableErr = readErr
			return result
		}
		result.err = readErr
		return result
	}
	target := parseDotGitTarget(path, string(data))
	result.dotGitTarget = target
	if target != "" {
		if gitDirInfo, statErr := os.Stat(target); statErr == nil && gitDirInfo.IsDir() {
			result.dotGitTargetIsDir = true
			result.dotGitTargetKey = pathKey(target)
			result.dotGitTargetParentKey = pathKey(filepath.Dir(target))
		}
	}
	return result
}

func parseDotGitTarget(worktreePath, content string) string {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "gitdir: ") {
		return ""
	}
	target := strings.TrimSpace(strings.TrimPrefix(trimmed, "gitdir: "))
	if target == "" || strings.ContainsAny(target, "\r\n") {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(worktreePath, target)
	}
	return filepath.Clean(target)
}

func isUnreadableProbeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrBacklinkProbeTimeout) || errors.Is(err, os.ErrDeadlineExceeded) || os.IsPermission(err) {
		return true
	}
	return isUnreadablePlatformError(err)
}

// lexicalProbeKey normalizes a path without touching the filesystem so it can
// safely key in-flight probes for paths whose stat/EvalSymlinks might hang.
func lexicalProbeKey(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	}
	return path
}

func (r *Repository) effectiveProbeTracker() *probeFlightTracker {
	if r != nil && r.probeTracker != nil {
		return r.probeTracker
	}
	return defaultProbeTracker
}

func (r *Repository) effectiveProbeTimeout() time.Duration {
	if r != nil && r.probeTimeout > 0 {
		return r.probeTimeout
	}
	return DefaultBacklinkProbeTimeout
}

func (r *Repository) probeCheckout(ctx context.Context, path string) (checkoutProbe, error) {
	return r.effectiveProbeTracker().probe(ctx, path, r.effectiveProbeTimeout())
}

func (r *Repository) probeCheckouts(ctx context.Context, paths []string) (map[string]checkoutProbe, error) {
	return r.effectiveProbeTracker().probeAll(ctx, paths, r.effectiveProbeTimeout())
}

// probePathKeys resolves comparableWorktreePath for paths concurrently under the
// repository's probe timeout without reading checkout .git backlinks.
func (r *Repository) probePathKeys(ctx context.Context, paths []string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unique := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		key := lexicalProbeKey(path)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, path)
	}
	keys := make(map[string]string, len(unique))
	if len(unique) == 0 {
		return keys, nil
	}
	timeout := r.effectiveProbeTimeout()
	resolveOne := func(path string) (string, error) {
		lex := lexicalProbeKey(path)
		// If a checkout probe for this path is already stalled, avoid spawning
		// another blocked stat/EvalSymlinks syscall and fall back to lexical key.
		tracker := r.effectiveProbeTracker()
		tracker.mu.Lock()
		if flight := tracker.inFlight[lex]; flight != nil && (flight.stalled || time.Since(flight.startedAt) >= timeout) {
			tracker.mu.Unlock()
			return lex, nil
		}
		tracker.mu.Unlock()

		done := make(chan string, 1)
		go func() {
			done <- comparableWorktreePath(path)
		}()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case resolved := <-done:
			return resolved, nil
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
			return lex, nil
		}
	}
	if len(unique) == 1 {
		resolved, err := resolveOne(unique[0])
		if err != nil {
			return nil, err
		}
		keys[lexicalProbeKey(unique[0])] = resolved
		return keys, nil
	}
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	for _, path := range unique {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			resolved, err := resolveOne(target)
			mu.Lock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
			} else {
				keys[lexicalProbeKey(target)] = resolved
			}
			mu.Unlock()
		}(path)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return keys, nil
}

// ReadWorktreeBacklink reads the direct .git claim without consulting Git,
// using a bounded checkout probe so hung or permission-denied paths do not
// block indefinitely.
func ReadWorktreeBacklink(ctx context.Context, path string) (string, error) {
	res, err := defaultProbeTracker.probe(ctx, path, DefaultBacklinkProbeTimeout)
	if err != nil {
		return "", err
	}
	if res.unreadable {
		return "", &BacklinkUnreadableError{
			Path:   path,
			Reason: res.unreadableReason,
			Err:    res.unreadableErr,
		}
	}
	if res.err != nil {
		return "", res.err
	}
	return res.dotGitTarget, nil
}
