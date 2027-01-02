package utils

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultPathProbeTimeout bounds a single filesystem metadata check on a
	// configured path (such as a registered project or workspace) so one dead
	// network mount cannot stall commands operating on healthy repositories.
	DefaultPathProbeTimeout = 2 * time.Second

	defaultPathProbeActiveSlots = 32
	defaultPathProbeMaxStalled  = 256
)

// ErrPathProbeTimeout reports that inspecting a filesystem path timed out or
// was skipped because an earlier probe on that path or an ancestor is still
// stalled.
var ErrPathProbeTimeout = errors.New("timed out inspecting path")

type pathProbeFlightKey struct {
	kind string
	path string
}

type pathProbeFlight struct {
	done        chan struct{}
	deadline    time.Time
	markStalled func()
	stalled     bool
	completed   bool
	value       any
	err         error
}

// PathProbeTracker runs bounded, deduplicated filesystem probes and remembers
// paths whose probes are still blocked so later checks fail fast without
// spawning additional goroutines.
type PathProbeTracker struct {
	activeSem  chan struct{}
	maxStalled int
	timeout    time.Duration

	mu           sync.Mutex
	inFlight     map[pathProbeFlightKey]*pathProbeFlight
	stalled      int
	stalledPaths map[string]int
}

var defaultPathProbeTracker = NewPathProbeTracker(
	defaultPathProbeActiveSlots,
	defaultPathProbeMaxStalled,
	DefaultPathProbeTimeout,
)

// NewPathProbeTracker creates a bounded tracker for filesystem probes.
func NewPathProbeTracker(activeSlots, maxStalled int, timeout time.Duration) *PathProbeTracker {
	if activeSlots < 1 {
		activeSlots = defaultPathProbeActiveSlots
	}
	if maxStalled < 1 {
		maxStalled = defaultPathProbeMaxStalled
	}
	if timeout <= 0 {
		timeout = DefaultPathProbeTimeout
	}
	return &PathProbeTracker{
		activeSem:    make(chan struct{}, activeSlots),
		maxStalled:   maxStalled,
		timeout:      timeout,
		inFlight:     make(map[pathProbeFlightKey]*pathProbeFlight),
		stalledPaths: make(map[string]int),
	}
}

func lexicalPathProbeKey(path string) string {
	if path == "" {
		return ""
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	}
	return path
}

func (t *PathProbeTracker) isPathStalledLocked(pathKey string) bool {
	if len(t.stalledPaths) == 0 || pathKey == "" {
		return false
	}
	current := pathKey
	for {
		if t.stalledPaths[current] > 0 {
			return true
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
		current = parent
	}
}

// IsStalled reports whether path or one of its ancestor directories currently
// has a stalled filesystem probe.
func (t *PathProbeTracker) IsStalled(path string) bool {
	key := lexicalPathProbeKey(path)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.isPathStalledLocked(key)
}

func (t *PathProbeTracker) run(ctx context.Context, path, kind string, op func() (any, error)) (any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pathKey := lexicalPathProbeKey(path)
	flightKey := pathProbeFlightKey{kind: kind, path: pathKey}
	deadline := time.Now().Add(t.timeout)

	t.mu.Lock()
	if t.isPathStalledLocked(pathKey) {
		t.mu.Unlock()
		return nil, ErrPathProbeTimeout
	}
	if flight := t.inFlight[flightKey]; flight != nil {
		now := time.Now()
		flightStalled := flight.stalled || !now.Before(flight.deadline)
		flightRemaining := flight.deadline.Sub(now)
		t.mu.Unlock()
		if flightStalled {
			return nil, ErrPathProbeTimeout
		}
		return waitForPathProbeFlight(ctx, flight, min(time.Until(deadline), flightRemaining))
	}
	if t.stalled >= t.maxStalled {
		t.mu.Unlock()
		return nil, ErrPathProbeTimeout
	}
	t.mu.Unlock()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, ErrPathProbeTimeout
	}
	slotTimer := time.NewTimer(remaining)
	select {
	case t.activeSem <- struct{}{}:
		slotTimer.Stop()
	case <-ctx.Done():
		slotTimer.Stop()
		return nil, ctx.Err()
	case <-slotTimer.C:
		return nil, ErrPathProbeTimeout
	}

	var releaseSlot sync.Once
	releaseActive := func() {
		releaseSlot.Do(func() { <-t.activeSem })
	}

	t.mu.Lock()
	if t.isPathStalledLocked(pathKey) {
		t.mu.Unlock()
		releaseActive()
		return nil, ErrPathProbeTimeout
	}
	if flight := t.inFlight[flightKey]; flight != nil {
		now := time.Now()
		flightStalled := flight.stalled || !now.Before(flight.deadline)
		flightRemaining := flight.deadline.Sub(now)
		t.mu.Unlock()
		releaseActive()
		if flightStalled {
			return nil, ErrPathProbeTimeout
		}
		return waitForPathProbeFlight(ctx, flight, min(time.Until(deadline), flightRemaining))
	}
	if t.stalled >= t.maxStalled {
		t.mu.Unlock()
		releaseActive()
		return nil, ErrPathProbeTimeout
	}
	remaining = time.Until(deadline)
	if remaining <= 0 {
		t.mu.Unlock()
		releaseActive()
		return nil, ErrPathProbeTimeout
	}
	flight := &pathProbeFlight{
		done:     make(chan struct{}),
		deadline: deadline,
	}
	markStalled := func() {
		t.mu.Lock()
		if !flight.completed && !flight.stalled {
			flight.stalled = true
			t.stalled++
			if pathKey != "" {
				t.stalledPaths[pathKey]++
			}
		}
		t.mu.Unlock()
		releaseActive()
	}
	flight.markStalled = markStalled
	t.inFlight[flightKey] = flight
	t.mu.Unlock()

	watchdog := time.AfterFunc(remaining, markStalled)
	go func() {
		value, err := op()
		watchdog.Stop()
		t.mu.Lock()
		flight.value = value
		flight.err = err
		flight.completed = true
		if t.inFlight[flightKey] == flight {
			delete(t.inFlight, flightKey)
		}
		if flight.stalled {
			t.stalled--
			if pathKey != "" {
				if t.stalledPaths[pathKey] <= 1 {
					delete(t.stalledPaths, pathKey)
				} else {
					t.stalledPaths[pathKey]--
				}
			}
		}
		t.mu.Unlock()
		releaseActive()
		close(flight.done)
	}()

	return waitForPathProbeFlight(ctx, flight, remaining)
}

func waitForPathProbeFlight(ctx context.Context, flight *pathProbeFlight, wait time.Duration) (any, error) {
	if wait <= 0 {
		return nil, ErrPathProbeTimeout
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.value, flight.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		if flight.markStalled != nil {
			flight.markStalled()
		}
		return nil, ErrPathProbeTimeout
	}
}

// RunPathProbeBounded executes a filesystem probe for path under the shared
// bounded tracker so a hung mount cannot stall unrelated operations.
func RunPathProbeBounded[T any](ctx context.Context, path, kind string, op func() (T, error)) (T, error) {
	return runPathProbeOnTracker(defaultPathProbeTracker, ctx, path, kind, op)
}

func runPathProbeOnTracker[T any](t *PathProbeTracker, ctx context.Context, path, kind string, op func() (T, error)) (T, error) {
	var zero T
	raw, err := t.run(ctx, path, kind, func() (any, error) {
		return op()
	})
	if err != nil {
		return zero, err
	}
	if raw == nil {
		return zero, nil
	}
	return raw.(T), nil
}

// IsPathStalled reports whether path or an ancestor directory currently has a
// stalled filesystem probe in the shared tracker.
func IsPathStalled(path string) bool {
	return defaultPathProbeTracker.IsStalled(path)
}

// ResolveSymlinksBounded runs filepath.EvalSymlinks under the shared bounded
// probe tracker.
func ResolveSymlinksBounded(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	return RunPathProbeBounded(ctx, path, "eval-symlinks", func() (string, error) {
		return filepath.EvalSymlinks(path)
	})
}

// ResolvePathBounded resolves symlinks and platform path spelling under the
// shared bounded probe tracker.
func ResolvePathBounded(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	return RunPathProbeBounded(ctx, path, "resolve-path", func() (string, error) {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		return StoredPath(filepath.Clean(resolved)), nil
	})
}

// StatBounded runs os.Stat under the shared bounded probe tracker.
func StatBounded(ctx context.Context, path string) (os.FileInfo, error) {
	return RunPathProbeBounded(ctx, path, "stat", func() (os.FileInfo, error) {
		return os.Stat(path)
	})
}

// LstatBounded runs os.Lstat under the shared bounded probe tracker.
func LstatBounded(ctx context.Context, path string) (os.FileInfo, error) {
	return RunPathProbeBounded(ctx, path, "lstat", func() (os.FileInfo, error) {
		return os.Lstat(path)
	})
}

// CanonicalPathBounded behaves like CanonicalPath but bounds filesystem
// resolution so a hung mount falls back to the cleaned absolute path.
func CanonicalPathBounded(ctx context.Context, path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if resolved, err := ResolvePathBounded(ctx, path); err == nil && resolved != "" {
		return resolved
	}
	return filepath.Clean(path)
}

// PathKeyBounded returns a canonical path key using bounded filesystem
// resolution.
func PathKeyBounded(ctx context.Context, path string) string {
	return platformPathKey(CanonicalPathBounded(ctx, path), runtime.GOOS)
}

// IsSameOrChildPathBounded is IsSameOrChildPath using bounded filesystem
// resolution so a hung mount falls back to lexical path comparison.
func IsSameOrChildPathBounded(ctx context.Context, path, parent string) bool {
	if path == "" || parent == "" {
		return false
	}
	return isSameOrChildPath(CanonicalPathBounded(ctx, path), CanonicalPathBounded(ctx, parent))
}

// ExpandExistingPathContext is ExpandExistingPath with a bounded existence
// check so a path containing "$" on a hung mount does not stall expansion.
func ExpandExistingPathContext(ctx context.Context, path string, expand func(string) (string, error)) (string, error) {
	if filepath.IsAbs(path) && strings.Contains(path, "$") {
		if _, err := LstatBounded(ctx, path); err == nil {
			return path, nil
		}
	}
	return expand(path)
}
