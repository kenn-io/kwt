// Package registry provides global worktree tracking across repositories.
package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	repositoryurl "go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

// WorktreeEntry represents a registered worktree.
type WorktreeEntry struct {
	Repository             string     `json:"repository"`
	Branch                 string     `json:"branch"`
	Path                   string     `json:"path"`
	Hash                   string     `json:"hash"`
	IsMain                 bool       `json:"is_main"`
	RegisteredAt           time.Time  `json:"registered_at"`
	ExpiresAt              *time.Time `json:"expires_at,omitempty"`
	Generation             string     `json:"generation,omitempty"`
	CreationToken          string     `json:"creation_token,omitempty"`
	UnreviewedRemoteSource bool       `json:"unreviewed_remote_source,omitempty"`
	unknownFields          map[string]json.RawMessage
}

// Preserve fields written by newer versions across read-modify-write operations.
type worktreeEntryJSON WorktreeEntry

func (e *WorktreeEntry) UnmarshalJSON(data []byte) error {
	var decoded worktreeEntryJSON
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, key := range []string{"repository", "branch", "path", "hash", "is_main", "registered_at", "expires_at", "generation", "creation_token", "unreviewed_remote_source"} {
		delete(fields, key)
	}
	*e = WorktreeEntry(decoded)
	if len(fields) > 0 {
		e.unknownFields = fields
	}
	return nil
}

func (e WorktreeEntry) MarshalJSON() ([]byte, error) {
	data, err := json.Marshal(worktreeEntryJSON(e))
	if err != nil || len(e.unknownFields) == 0 {
		return data, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for key, value := range e.unknownFields {
		fields[key] = value
	}
	return json.Marshal(fields)
}

// IsExpired returns true if the worktree has an expiration date that has passed.
func (e *WorktreeEntry) IsExpired() bool {
	if e.ExpiresAt == nil {
		return false
	}
	return time.Now().After(*e.ExpiresAt)
}

// Registry manages global worktree tracking.
type Registry struct {
	mu           sync.RWMutex
	entries      map[string]*WorktreeEntry // key is path
	path         string
	pathResolver *pathResolver
}

func (r *Registry) resolver() *pathResolver {
	if r != nil && r.pathResolver != nil {
		return r.pathResolver
	}
	return defaultPathResolver
}

const (
	creationLockPrefix = ".creation-"
	creationLockSuffix = ".lock"
)

// New creates a new registry instance.
func New() (*Registry, error) {
	return NewAt(currentDir())
}

// NewForLocks opens the registry only for its creation locks, which do not
// depend on registry.json. It works when that file cannot be read.
func NewForLocks() (*Registry, error) {
	return openDir(currentDir())
}

func currentDir() string {
	registryDir := os.Getenv("KWT_HOME")
	if registryDir != "" {
		if expanded, err := utils.ExpandPath(registryDir); err == nil {
			registryDir = expanded
		}
	} else {
		userHome, _ := os.UserHomeDir()
		registryDir = platformRegistryDir(userHome, os.Getenv)
	}
	return registryDir
}

// NewAt opens the registry rooted at an explicit kwt home.
func NewAt(registryDir string) (*Registry, error) {
	r, err := openDir(registryDir)
	if err != nil {
		return nil, err
	}
	if err := r.load(); err != nil {
		return nil, err
	}
	return r, nil
}

func openDir(registryDir string) (*Registry, error) {
	if registryDir == "" {
		return nil, fmt.Errorf("registry home is empty")
	}
	if !filepath.IsAbs(registryDir) {
		return nil, fmt.Errorf("registry home must be absolute")
	}
	if err := os.MkdirAll(registryDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create registry directory: %w", err)
	}

	return &Registry{
		entries: make(map[string]*WorktreeEntry),
		path:    filepath.Join(registryDir, "registry.json"),
	}, nil
}

// DirFor returns the registry folder of a process that uses the kwt home. The
// user's home folder and the environment are that process's, so the daemon
// finds the folder its caller uses. Without KWT_HOME, the registry is in the
// platform's config folder, unlike everything else in the kwt home.
func DirFor(home, userHome string, getenv func(string) string) string {
	if getenv("KWT_HOME") != "" ||
		PathKey(home) != PathKey(filepath.Join(userHome, ".config", "kwt")) {
		return home
	}
	return platformRegistryDir(userHome, getenv)
}

// platformRegistryDir follows os.UserConfigDir for another process's
// environment.
func platformRegistryDir(userHome string, getenv func(string) string) string {
	var configDir string
	switch runtime.GOOS {
	case "darwin":
		configDir = filepath.Join(userHome, "Library", "Application Support")
	case "windows":
		configDir = getenv("AppData")
	default:
		configDir = getenv("XDG_CONFIG_HOME")
	}
	if !filepath.IsAbs(configDir) {
		configDir = filepath.Join(userHome, ".config")
	}
	return filepath.Join(configDir, "kwt")
}

// load reads the registry from disk.
func (r *Registry) load() error {
	entries, err := loadEntries(r.path)
	if err != nil {
		return err
	}

	r.mu.Lock()
	r.entries = entries
	r.mu.Unlock()
	return nil
}

func loadEntries(path string) (map[string]*WorktreeEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]*WorktreeEntry), nil
		}
		return nil, fmt.Errorf("failed to read registry: %w", err)
	}

	if len(data) == 0 {
		return make(map[string]*WorktreeEntry), nil
	}

	var entries []*WorktreeEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("failed to unmarshal registry: %w", err)
	}

	result := make(map[string]*WorktreeEntry, len(entries))
	for _, entry := range entries {
		if entry == nil {
			return nil, errors.New("registry contains a null entry")
		}
		if _, exists := result[entry.Path]; exists {
			return nil, fmt.Errorf("registry contains duplicate path %q", entry.Path)
		}
		result[entry.Path] = entry
	}
	return result, nil
}

func saveEntries(path string, entriesByPath map[string]*WorktreeEntry) error {
	entries := make([]*WorktreeEntry, 0, len(entriesByPath))
	for _, entry := range entriesByPath {
		entries = append(entries, entry)
	}

	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal registry: %w", err)
	}
	data = append(data, '\n')

	mode := os.FileMode(0600)
	if info, statErr := os.Stat(path); statErr == nil {
		existing := info.Mode().Perm()
		if existing&^os.FileMode(0600) == 0 {
			mode = existing
		}
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".registry-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create registry temp file: %w", err)
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return fmt.Errorf("failed to set registry temp permissions: %w", err)
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return fmt.Errorf("failed to write registry temp file: %w", err)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("failed to sync registry temp file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("failed to close registry temp file: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("failed to replace registry: %w", err)
	}
	return nil
}

func (r *Registry) mutate(
	change func(map[string]*WorktreeEntry) bool,
) error {
	return r.mutateChecked(func(entries map[string]*WorktreeEntry) (bool, error) {
		return change(entries), nil
	})
}

func (r *Registry) mutateChecked(
	change func(map[string]*WorktreeEntry) (bool, error),
) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(r.path), 0755); err != nil {
		return fmt.Errorf("failed to create registry directory: %w", err)
	}
	lock := flock.New(r.path+".lock", flock.SetPermissions(0600))
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("failed to lock registry: %w", err)
	}
	defer func() { _ = lock.Unlock() }()

	entries, err := loadEntries(r.path)
	if err != nil {
		return err
	}
	changed, err := change(entries)
	if err != nil {
		r.entries = entries
		return err
	}
	if changed {
		if err := saveEntries(r.path, entries); err != nil {
			return err
		}
	}
	r.entries = entries
	return nil
}

func (r *Registry) mutateForPath(
	path string,
	allowExactOnTimeout bool,
	change func(map[string]*WorktreeEntry, []string) (bool, error),
) error {
	preEntries, err := loadEntries(r.path)
	if err != nil {
		preEntries = nil
	}
	resolved := r.resolver().resolveAll(collectPathsToResolve(path, preEntries))
	want := resolved[path]
	if !want.ok && !allowExactOnTimeout {
		return fmt.Errorf("resolve worktree path %s: %w", path, ErrPathResolveTimeout)
	}

	const maxAttempts = 16
	for range maxAttempts {
		missing, err := r.tryMutateForPath(path, want, allowExactOnTimeout, resolved, change)
		if err != nil {
			return err
		}
		if len(missing) == 0 {
			return nil
		}
		extra := r.resolver().resolveAll(missing)
		maps.Copy(resolved, extra)
	}
	return fmt.Errorf("registry entries changed repeatedly while resolving %s", path)
}

func (r *Registry) tryMutateForPath(
	path string,
	want resolvedPathKey,
	allowExactOnTimeout bool,
	resolved map[string]resolvedPathKey,
	change func(map[string]*WorktreeEntry, []string) (bool, error),
) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(r.path), 0755); err != nil {
		return nil, fmt.Errorf("failed to create registry directory: %w", err)
	}
	lock := flock.New(r.path+".lock", flock.SetPermissions(0600))
	if err := lock.Lock(); err != nil {
		return nil, fmt.Errorf("failed to lock registry: %w", err)
	}
	defer func() { _ = lock.Unlock() }()

	entries, err := loadEntries(r.path)
	if err != nil {
		return nil, err
	}
	if !want.ok {
		if !allowExactOnTimeout || !hasExactRecordedPath(entries, path) {
			return nil, fmt.Errorf("resolve worktree path %s: %w", path, ErrPathResolveTimeout)
		}
	} else {
		var missing []string
		for key, entry := range entries {
			if key == path || entry.Path == path {
				continue
			}
			if _, ok := resolved[entry.Path]; !ok {
				missing = append(missing, entry.Path)
			}
		}
		if len(missing) > 0 {
			return missing, nil
		}
	}

	keys := matchingResolvedKeys(entries, path, want, resolved)
	changed, err := change(entries, keys)
	if err != nil {
		r.entries = entries
		return nil, err
	}
	if changed {
		if err := saveEntries(r.path, entries); err != nil {
			return nil, err
		}
	}
	r.entries = entries
	return nil, nil
}

// Register adds or updates a worktree entry.
func (r *Registry) Register(entry *WorktreeEntry) error {
	copied := *entry
	if copied.RegisteredAt.IsZero() {
		copied.RegisteredAt = time.Now()
	}
	return r.mutateForPath(copied.Path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		fields := maps.Clone(copied.unknownFields)
		for _, key := range keys {
			for name, value := range entries[key].unknownFields {
				if previous, exists := fields[name]; exists && !bytes.Equal(previous, value) {
					return false, fmt.Errorf("conflicting unknown registry field %q", name)
				}
				if fields == nil {
					fields = make(map[string]json.RawMessage)
				}
				fields[name] = value
			}
		}
		copied.unknownFields = fields
		for _, key := range keys {
			delete(entries, key)
		}
		entries[copied.Path] = &copied
		return true, nil
	})
}

// CompareAndSwap replaces a path only while its complete registry entry still
// matches the caller's observed state. A nil expected entry claims an
// unregistered path; a nil replacement removes the matched entry.
func (r *Registry) CompareAndSwap(
	path string,
	expected *WorktreeEntry,
	replacement *WorktreeEntry,
) (bool, error) {
	var copied *WorktreeEntry
	if replacement != nil {
		value := *replacement
		if value.RegisteredAt.IsZero() {
			value.RegisteredAt = time.Now()
		}
		copied = &value
	}

	replaced := false
	err := r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if expected == nil {
			if len(keys) != 0 {
				return false, nil
			}
		} else {
			if len(keys) != 1 ||
				!sameWorktreeEntry(entries[keys[0]], expected) {
				return false, nil
			}
		}
		if copied != nil && len(keys) == 1 && copied.unknownFields == nil {
			copied.unknownFields = entries[keys[0]].unknownFields
		}
		for _, key := range keys {
			delete(entries, key)
		}
		if copied != nil {
			entries[copied.Path] = copied
		}
		replaced = true
		return true, nil
	})
	return replaced, err
}

// CompareAndSwapAliases collapses one complete canonical-path alias group only
// while every stored entry still matches the inspected group. A non-nil
// retained entry must be one of the expected entries; nil removes the complete
// group. Active creation ownership always prevents mutation.
func (r *Registry) CompareAndSwapAliases(
	expected []*WorktreeEntry,
	retained *WorktreeEntry,
) (bool, error) {
	if len(expected) < 2 {
		return false, nil
	}
	expectedPaths := make([]string, 0, len(expected))
	for _, entry := range expected {
		if entry == nil {
			return false, nil
		}
		expectedPaths = append(expectedPaths, entry.Path)
	}
	resolvedExpected := r.resolver().resolveAll(expectedPaths)
	groupPath := expected[0].Path
	groupResolved := resolvedExpected[groupPath]
	if !groupResolved.ok {
		return false, fmt.Errorf("resolve worktree path %s: %w", groupPath, ErrPathResolveTimeout)
	}
	retainedExpected := retained == nil
	for _, entry := range expected {
		entryResolved := resolvedExpected[entry.Path]
		if !entryResolved.ok {
			return false, fmt.Errorf("resolve worktree path %s: %w", entry.Path, ErrPathResolveTimeout)
		}
		if entryResolved.key != groupResolved.key {
			return false, nil
		}
		if retained != nil && sameWorktreeEntry(entry, retained) {
			retainedExpected = true
		}
	}
	if !retainedExpected {
		return false, nil
	}

	var copied *WorktreeEntry
	if retained != nil {
		value := *retained
		copied = &value
	}
	replaced := false
	err := r.mutateForPath(groupPath, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if len(keys) != len(expected) {
			return false, nil
		}
		matched := make([]bool, len(expected))
		for _, key := range keys {
			current := entries[key]
			if current == nil || current.CreationToken != "" {
				return false, nil
			}
			found := false
			for index, wanted := range expected {
				if !matched[index] && sameWorktreeEntry(current, wanted) {
					matched[index] = true
					found = true
					break
				}
			}
			if !found {
				return false, nil
			}
		}
		if copied != nil {
			fields := maps.Clone(copied.unknownFields)
			for _, key := range keys {
				for name, value := range entries[key].unknownFields {
					if previous, exists := fields[name]; exists && !bytes.Equal(previous, value) {
						return false, fmt.Errorf("conflicting unknown registry field %q", name)
					}
					if fields == nil {
						fields = make(map[string]json.RawMessage)
					}
					fields[name] = value
				}
			}
			copied.unknownFields = fields
		}
		for _, key := range keys {
			delete(entries, key)
		}
		if copied != nil {
			entries[copied.Path] = copied
		}
		replaced = true
		return true, nil
	})
	return replaced, err
}

// RemoveIfMatchAfter runs removal while the complete observed registry state
// remains unchanged under the registry lock. A nil expected value claims an
// absent entry; a matching entry is deleted only after removal succeeds.
func (r *Registry) RemoveIfMatchAfter(
	path string,
	expected *WorktreeEntry,
	removal func() error,
) (bool, error) {
	removed := false
	err := r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if expected == nil {
			if len(keys) != 0 {
				return false, nil
			}
			if err := removal(); err != nil {
				return false, err
			}
			removed = true
			return false, nil
		}
		if len(keys) != 1 || !sameWorktreeEntry(entries[keys[0]], expected) {
			return false, nil
		}
		if err := removal(); err != nil {
			return false, err
		}
		delete(entries, keys[0])
		removed = true
		return true, nil
	})
	return removed, err
}

// EntryMatches reports whether path still has the complete observed registry
// entry after refreshing from disk under the registry lock. A nil expected
// entry matches only while the path remains unregistered.
func (r *Registry) EntryMatches(path string, expected *WorktreeEntry) (bool, error) {
	matched := false
	err := r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if expected == nil {
			matched = len(keys) == 0
		} else {
			matched = len(keys) == 1 &&
				sameWorktreeEntry(entries[keys[0]], expected)
		}
		return false, nil
	})
	return matched, err
}

// AcquireCreation holds path's creation ownership until the returned release
// function is called. The operating system releases the lock if the creating
// process exits, allowing a later operation to recover its provisional entry.
func (r *Registry) AcquireCreation(
	path string,
) (func() error, bool, error) {
	if err := os.MkdirAll(filepath.Dir(r.path), 0755); err != nil {
		return nil, false, fmt.Errorf(
			"failed to create registry directory: %w",
			err,
		)
	}
	lockPath := r.creationLockPath(path)
	lock, acquired, err := acquireCreationLock(lockPath)
	if err != nil {
		return nil, false, fmt.Errorf("lock worktree creation: %w", err)
	}
	if !acquired {
		return nil, false, nil
	}
	return func() error { return releaseCreationLock(lock, lockPath) }, true, nil
}

func (r *Registry) creationLockPath(path string) string {
	// Creation makes the path exist while the lock is held, so the lock name
	// must not depend on the spelling that the volume reports afterward.
	pathHash := sha256.Sum256([]byte(utils.RecordedPathKey(resolveExistingAncestor(path))))
	return filepath.Join(
		filepath.Dir(r.path),
		fmt.Sprintf("%s%x%s", creationLockPrefix, pathHash, creationLockSuffix),
	)
}

// MayBeLocked reports whether a creation or removal may own path. Unlike
// CreationActive it only looks for the lock file, because a removal tries the
// lock once and would fail if this check held it. A file that a crash left
// behind, or that Windows keeps, also counts.
func (r *Registry) MayBeLocked(path string) bool {
	_, err := os.Lstat(r.creationLockPath(path))
	return !errors.Is(err, os.ErrNotExist)
}

func acquireCreationLock(lockPath string) (*flock.Flock, bool, error) {
	const maxAttempts = 8
	for range maxAttempts {
		lock := flock.New(lockPath, flock.SetPermissions(0o600))
		acquired, err := lock.TryLock()
		if err != nil {
			return nil, false, err
		}
		if !acquired {
			return nil, false, nil
		}
		matches, err := creationLockMatchesPath(lock, lockPath)
		if err != nil {
			return nil, false, errors.Join(err, lock.Unlock())
		}
		if matches {
			return lock, true, nil
		}
		if err := lock.Unlock(); err != nil {
			return nil, false, err
		}
	}
	return nil, false, fmt.Errorf("lock file identity changed during %d attempts", maxAttempts)
}

func creationLockMatchesPath(lock *flock.Flock, lockPath string) (bool, error) {
	held, err := lock.Stat()
	if err != nil {
		return false, fmt.Errorf("inspect held lock file: %w", err)
	}
	current, err := os.Stat(lockPath)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect lock file path: %w", err)
	}
	return os.SameFile(held, current), nil
}

func releaseCreationLock(lock *flock.Flock, lockPath string) error {
	var removeErr error
	if runtime.GOOS != "windows" {
		removeErr = os.Remove(lockPath)
		if os.IsNotExist(removeErr) {
			removeErr = nil
		} else if removeErr != nil {
			removeErr = fmt.Errorf("remove worktree creation lock: %w", removeErr)
		}
	}
	unlockErr := lock.Unlock()
	if unlockErr != nil {
		unlockErr = fmt.Errorf("unlock worktree creation: %w", unlockErr)
	}
	return errors.Join(removeErr, unlockErr)
}

// CleanupCreationLocks removes inactive creation locks left by older kwt
// versions or processes that exited without releasing ownership.
func (r *Registry) CleanupCreationLocks() error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir := filepath.Dir(r.path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("list worktree creation locks: %w", err)
	}
	for _, entry := range entries {
		if !creationLockName(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect worktree creation lock %s: %w", entry.Name(), err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		lockPath := filepath.Join(dir, entry.Name())
		lock, acquired, err := acquireCreationLock(lockPath)
		if err != nil {
			return fmt.Errorf("inspect worktree creation lock %s: %w", entry.Name(), err)
		}
		if !acquired {
			continue
		}
		if err := releaseCreationLock(lock, lockPath); err != nil {
			return fmt.Errorf("clean worktree creation lock %s: %w", entry.Name(), err)
		}
	}
	return nil
}

func creationLockName(name string) bool {
	if !strings.HasPrefix(name, creationLockPrefix) ||
		!strings.HasSuffix(name, creationLockSuffix) {
		return false
	}
	digest := strings.TrimSuffix(
		strings.TrimPrefix(name, creationLockPrefix),
		creationLockSuffix,
	)
	if len(digest) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// CreationActive reports whether another process currently owns path's
// creation lock. A persisted token without a lock is abandoned state.
func (r *Registry) CreationActive(path string) (bool, error) {
	// Taking the lock would create its file, which Windows then keeps, and
	// MayBeLocked would report the path as locked from then on.
	if !r.MayBeLocked(path) {
		return false, nil
	}
	release, acquired, err := r.AcquireCreation(path)
	if err != nil {
		return false, err
	}
	if !acquired {
		return true, nil
	}
	if err := release(); err != nil {
		return false, fmt.Errorf("release worktree creation inspection: %w", err)
	}
	return false, nil
}

// CompleteCreation finalizes only the provisional owner named by token. Other
// fields are retained so acknowledgement or metadata updates are not lost.
func (r *Registry) CompleteCreation(
	path string,
	token string,
	generation string,
) (bool, error) {
	completed := false
	err := r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if len(keys) != 1 || entries[keys[0]].CreationToken != token {
			return false, nil
		}
		entry := entries[keys[0]]
		entry.CreationToken = ""
		entry.Generation = generation
		completed = true
		return true, nil
	})
	return completed, err
}

// ReclaimCreation transfers an abandoned provisional entry to a new owner.
func (r *Registry) ReclaimCreation(
	path string,
	token string,
	replacement *WorktreeEntry,
) (bool, error) {
	copied := *replacement
	if copied.RegisteredAt.IsZero() {
		copied.RegisteredAt = time.Now()
	}
	reclaimed := false
	err := r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if len(keys) != 1 || entries[keys[0]].CreationToken != token {
			return false, nil
		}
		delete(entries, keys[0])
		entries[copied.Path] = &copied
		reclaimed = true
		return true, nil
	})
	return reclaimed, err
}

// AbortCreation restores the state replaced by token, preserving any
// acknowledgement made while creation was active.
func (r *Registry) AbortCreation(
	path string,
	token string,
	previous *WorktreeEntry,
) (bool, error) {
	aborted := false
	err := r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if len(keys) != 1 || entries[keys[0]].CreationToken != token {
			return false, nil
		}
		current := entries[keys[0]]
		delete(entries, keys[0])
		if previous != nil {
			restored := *previous
			restored.UnreviewedRemoteSource =
				previous.UnreviewedRemoteSource &&
					current.UnreviewedRemoteSource
			entries[restored.Path] = &restored
		}
		aborted = true
		return true, nil
	})
	return aborted, err
}

// SetExpirationIfGeneration updates expiration metadata only while path still
// names generation. Unrelated fields are retained.
func (r *Registry) SetExpirationIfGeneration(
	path string,
	generation string,
	repository string,
	branch string,
	expiresAt *time.Time,
) (bool, error) {
	repository, _ = repositoryurl.CanonicalRepositoryIdentity(repository)
	updated := false
	err := r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		if len(keys) == 0 {
			entries[path] = &WorktreeEntry{
				Repository:   repository,
				Branch:       branch,
				Path:         path,
				RegisteredAt: time.Now(),
				ExpiresAt:    expiresAt,
				Generation:   generation,
			}
			updated = true
			return true, nil
		}
		if len(keys) != 1 {
			return false, nil
		}
		entry := entries[keys[0]]
		if entry.CreationToken != "" ||
			entry.Generation != generation {
			return false, nil
		}
		entry.Repository = repository
		entry.Branch = branch
		entry.Path = path
		entry.IsMain = false
		entry.ExpiresAt = expiresAt
		updated = true
		return true, nil
	})
	return updated, err
}

func sameWorktreeEntry(left *WorktreeEntry, right *WorktreeEntry) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Repository == right.Repository &&
		left.Branch == right.Branch &&
		left.Path == right.Path &&
		left.Hash == right.Hash &&
		left.IsMain == right.IsMain &&
		left.RegisteredAt.Equal(right.RegisteredAt) &&
		sameOptionalTime(left.ExpiresAt, right.ExpiresAt) &&
		left.Generation == right.Generation &&
		left.CreationToken == right.CreationToken &&
		left.UnreviewedRemoteSource == right.UnreviewedRemoteSource &&
		maps.EqualFunc(left.unknownFields, right.unknownFields, func(a, b json.RawMessage) bool { return bytes.Equal(a, b) })
}

func sameOptionalTime(left *time.Time, right *time.Time) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Equal(*right)
}

// Unregister removes a worktree entry by path.
func (r *Registry) Unregister(path string) error {
	return r.mutateForPath(path, true, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		for _, key := range keys {
			delete(entries, key)
		}
		return len(keys) > 0, nil
	})
}

// UnregisterIfGeneration removes path only while its registry entry still
// names the generation the caller acted on.
func (r *Registry) UnregisterIfGeneration(
	path string,
	generation string,
) (bool, error) {
	removed := false
	err := r.mutateForPath(path, true, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		for _, key := range keys {
			if entries[key].CreationToken != "" ||
				entries[key].Generation != generation {
				continue
			}
			delete(entries, key)
			removed = true
		}
		return removed, nil
	})
	return removed, err
}

// List returns all registered worktrees.
func (r *Registry) List() []*WorktreeEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()

	entries := make([]*WorktreeEntry, 0, len(r.entries))
	for _, entry := range r.entries {
		entries = append(entries, entry)
	}

	return entries
}

// KnownWorktrees returns a function that lists the linked worktree folders of
// every repository kwt knows: those in this registry and those that Git records
// for projects. Each call reads both again, without the registry lock, so that
// removal can call it while holding that lock. What cannot be read is left out, and
// a nil registry lists only what Git records.
func (r *Registry) KnownWorktrees(ctx context.Context, projects []models.Project) func(context.Context) []string {
	roots := make([]string, len(projects))
	for i, project := range projects {
		roots[i] = project.Path
	}
	// Wait for a project that does not answer here, before the caller holds any
	// locks. Later calls skip it.
	shared.RegisteredPaths(ctx, roots)
	return func(ctx context.Context) []string {
		paths := shared.RegisteredPaths(ctx, roots)
		if r == nil {
			return paths
		}
		entries, _ := loadEntries(r.path)
		for _, entry := range entries {
			if !entry.IsMain {
				paths = append(paths, entry.Path)
			}
		}
		return paths
	}
}

// ListByRepository returns worktrees for a specific repository.
func (r *Registry) ListByRepository(repository string) []*WorktreeEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var entries []*WorktreeEntry
	for _, entry := range r.entries {
		if entry.Repository == repository {
			entries = append(entries, entry)
		}
	}

	return entries
}

// Get returns a worktree entry by path.
func (r *Registry) Get(path string) (*WorktreeEntry, bool) {
	return r.lookupEntry(path)
}

// IsUnreviewedRemoteSource reports whether path was created from remote
// content that has not yet been explicitly opened by the user.
func (r *Registry) IsUnreviewedRemoteSource(path string) bool {
	entry, ok := r.lookupEntry(path)
	return ok && entry.UnreviewedRemoteSource
}

// AcknowledgeRemoteSource marks a remote-source worktree as reviewed while
// preserving any other registry metadata such as its expiration.
func (r *Registry) AcknowledgeRemoteSource(path string) error {
	return r.mutateForPath(path, false, func(entries map[string]*WorktreeEntry, keys []string) (bool, error) {
		changed := false
		for _, key := range keys {
			if entries[key].UnreviewedRemoteSource {
				entries[key].UnreviewedRemoteSource = false
				changed = true
			}
		}
		return changed, nil
	})
}

func (r *Registry) lookupEntry(path string) (*WorktreeEntry, bool) {
	r.mu.RLock()
	if entry, ok := r.entries[path]; ok {
		copied := *entry
		r.mu.RUnlock()
		return &copied, true
	}
	candidates := make([]string, 0, len(r.entries))
	for _, entry := range r.entries {
		candidates = append(candidates, entry.Path)
	}
	r.mu.RUnlock()

	if len(candidates) == 0 {
		return nil, false
	}
	toResolve := make([]string, 0, len(candidates)+1)
	toResolve = append(toResolve, path)
	toResolve = append(toResolve, candidates...)
	resolved := r.resolver().resolveAll(toResolve)
	want := resolved[path]
	if !want.ok {
		return nil, false
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	if entry, ok := r.entries[path]; ok {
		copied := *entry
		return &copied, true
	}
	for _, entry := range r.entries {
		if entry.Path == path {
			copied := *entry
			return &copied, true
		}
		if got, ok := resolved[entry.Path]; ok && got.ok && got.key == want.key {
			copied := *entry
			return &copied, true
		}
	}
	return nil, false
}

// PathKey returns the canonical identity used for registry path matching. It
// resolves the nearest existing ancestor before restoring missing path
// components, then applies the platform's path comparison rules.
func PathKey(path string) string {
	if path == "" {
		return ""
	}
	return utils.PathKey(resolveExistingAncestor(path))
}

func resolveExistingAncestor(path string) string {
	if path == "" {
		return ""
	}
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	current := filepath.Clean(path)
	var missing []string
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved
		}
		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Clean(path)
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

// ListExpired returns all worktrees that have expired.
func (r *Registry) ListExpired() []*WorktreeEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var entries []*WorktreeEntry
	for _, entry := range r.entries {
		if entry.IsExpired() {
			entries = append(entries, entry)
		}
	}

	return entries
}

// Cleanup removes entries whose checkout no longer has a .git entry on disk.
// Paths are probed concurrently outside the registry lock with a time limit so
// an unresponsive mount neither stalls cleanup nor gets deleted.
func (r *Registry) Cleanup() error {
	preEntries, err := loadEntries(r.path)
	if err != nil {
		return err
	}
	if len(preEntries) == 0 {
		return nil
	}
	missing := make(map[string]*WorktreeEntry)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for key, entry := range preEntries {
		wg.Go(func() {
			probe, probeErr := shared.ProbeWorktreeDotGit(context.Background(), key)
			if probeErr != nil || probe.Err != nil || probe.Unreadable || probe.Exists {
				return
			}
			mu.Lock()
			missing[key] = entry
			mu.Unlock()
		})
	}
	wg.Wait()
	if len(missing) == 0 {
		return nil
	}
	return r.mutate(func(entries map[string]*WorktreeEntry) bool {
		changed := false
		for key, observed := range missing {
			if current, ok := entries[key]; ok && sameWorktreeEntry(current, observed) {
				delete(entries, key)
				changed = true
			}
		}
		return changed
	})
}
