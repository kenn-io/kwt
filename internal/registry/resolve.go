package registry

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	defaultPathResolveTimeout = 2 * time.Second
	defaultResolveActiveSlots = 32
	defaultMaxStalledResolves = 256
)

// ErrPathResolveTimeout reports that resolving a worktree path timed out,
// such as when the directory sits on an unresponsive network mount.
var ErrPathResolveTimeout = errors.New("timed out resolving worktree path")

type resolvedPathKey struct {
	key string
	ok  bool
}

type resolveFlight struct {
	done      chan struct{}
	deadline  time.Time
	stalled   bool
	completed bool
	result    string
}

type pathResolver struct {
	activeSem  chan struct{}
	maxStalled int
	timeout    time.Duration
	resolveFn  func(string) string

	mu       sync.Mutex
	inFlight map[string]*resolveFlight
	stalled  int
}

var defaultPathResolver = newPathResolver(
	defaultResolveActiveSlots,
	defaultMaxStalledResolves,
	defaultPathResolveTimeout,
	PathKey,
)

func newPathResolver(activeSlots, maxStalled int, timeout time.Duration, resolveFn func(string) string) *pathResolver {
	if activeSlots < 1 {
		activeSlots = defaultResolveActiveSlots
	}
	if maxStalled < 1 {
		maxStalled = defaultMaxStalledResolves
	}
	if timeout <= 0 {
		timeout = defaultPathResolveTimeout
	}
	if resolveFn == nil {
		resolveFn = PathKey
	}
	return &pathResolver{
		activeSem:  make(chan struct{}, activeSlots),
		maxStalled: maxStalled,
		timeout:    timeout,
		resolveFn:  resolveFn,
		inFlight:   make(map[string]*resolveFlight),
	}
}

// lexicalResolveKey normalizes a path without touching the filesystem so
// in-flight and stalled resolutions can be deduplicated safely.
func lexicalResolveKey(path string) string {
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

func (p *pathResolver) resolve(path string) resolvedPathKey {
	if path == "" {
		return resolvedPathKey{key: "", ok: true}
	}
	key := lexicalResolveKey(path)
	deadline := time.Now().Add(p.timeout)

	// Fast-path: join an in-flight resolution or fast-fail a stalled one.
	p.mu.Lock()
	if flight := p.inFlight[key]; flight != nil {
		now := time.Now()
		flightStalled := flight.stalled || !now.Before(flight.deadline)
		flightRemaining := flight.deadline.Sub(now)
		p.mu.Unlock()
		if flightStalled {
			return resolvedPathKey{}
		}
		return waitForResolveFlight(flight, min(time.Until(deadline), flightRemaining), nil)
	}
	if p.stalled >= p.maxStalled {
		p.mu.Unlock()
		return resolvedPathKey{}
	}
	p.mu.Unlock()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return resolvedPathKey{}
	}
	slotTimer := time.NewTimer(remaining)
	select {
	case p.activeSem <- struct{}{}:
		slotTimer.Stop()
	case <-slotTimer.C:
		return resolvedPathKey{}
	}

	var releaseSlot sync.Once
	releaseActive := func() {
		releaseSlot.Do(func() { <-p.activeSem })
	}

	p.mu.Lock()
	if flight := p.inFlight[key]; flight != nil {
		now := time.Now()
		flightStalled := flight.stalled || !now.Before(flight.deadline)
		flightRemaining := flight.deadline.Sub(now)
		p.mu.Unlock()
		releaseActive()
		if flightStalled {
			return resolvedPathKey{}
		}
		return waitForResolveFlight(flight, min(time.Until(deadline), flightRemaining), nil)
	}
	if p.stalled >= p.maxStalled {
		p.mu.Unlock()
		releaseActive()
		return resolvedPathKey{}
	}
	remaining = time.Until(deadline)
	if remaining <= 0 {
		p.mu.Unlock()
		releaseActive()
		return resolvedPathKey{}
	}
	flight := &resolveFlight{
		done:     make(chan struct{}),
		deadline: deadline,
	}
	p.inFlight[key] = flight
	p.mu.Unlock()

	markStalled := func() {
		p.mu.Lock()
		if !flight.completed && !flight.stalled {
			flight.stalled = true
			p.stalled++
		}
		p.mu.Unlock()
		releaseActive()
	}

	watchdog := time.AfterFunc(remaining, markStalled)
	go func() {
		result := p.resolveFn(path)
		watchdog.Stop()
		p.mu.Lock()
		flight.result = result
		flight.completed = true
		if p.inFlight[key] == flight {
			delete(p.inFlight, key)
		}
		if flight.stalled {
			p.stalled--
		}
		p.mu.Unlock()
		releaseActive()
		close(flight.done)
	}()

	return waitForResolveFlight(flight, remaining, markStalled)
}

func waitForResolveFlight(flight *resolveFlight, wait time.Duration, onTimeout func()) resolvedPathKey {
	if wait <= 0 {
		if onTimeout != nil {
			onTimeout()
		}
		return resolvedPathKey{}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-flight.done:
		return resolvedPathKey{key: flight.result, ok: true}
	case <-timer.C:
		if onTimeout != nil {
			onTimeout()
		}
		return resolvedPathKey{}
	}
}

func (p *pathResolver) resolveAll(paths []string) map[string]resolvedPathKey {
	unique := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		unique = append(unique, path)
	}
	results := make(map[string]resolvedPathKey, len(unique))
	if len(unique) == 0 {
		return results
	}
	if len(unique) == 1 {
		results[unique[0]] = p.resolve(unique[0])
		return results
	}

	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, path := range unique {
		wg.Go(func() {
			got := p.resolve(path)
			mu.Lock()
			results[path] = got
			mu.Unlock()
		})
	}
	wg.Wait()
	return results
}

func collectPathsToResolve(path string, entries map[string]*WorktreeEntry) []string {
	paths := make([]string, 0, len(entries)+1)
	paths = append(paths, path)
	for key, entry := range entries {
		if key == path || entry.Path == path {
			continue
		}
		paths = append(paths, entry.Path)
	}
	return paths
}

func matchingResolvedKeys(
	entries map[string]*WorktreeEntry,
	path string,
	want resolvedPathKey,
	resolved map[string]resolvedPathKey,
) []string {
	keys := make([]string, 0, 1)
	for key, entry := range entries {
		if key == path || entry.Path == path {
			keys = append(keys, key)
			continue
		}
		if want.ok {
			if got, ok := resolved[entry.Path]; ok && got.ok && got.key == want.key {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

func hasExactRecordedPath(entries map[string]*WorktreeEntry, path string) bool {
	if _, ok := entries[path]; ok {
		return true
	}
	for _, entry := range entries {
		if entry.Path == path {
			return true
		}
	}
	return false
}
