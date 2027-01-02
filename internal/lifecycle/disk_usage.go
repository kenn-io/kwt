package lifecycle

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kwt/internal/utils"
)

// WorktreeUsage summarizes disk footprint and idle/activity state for one worktree.
type WorktreeUsage struct {
	SizeBytes    int64
	LastActivity time.Time
	Idle         time.Duration
	Active       bool
}

// ProcessSnapshot captures running process working directories once so listing
// or cleaning many worktrees scans the process table a single time.
type ProcessSnapshot struct {
	cwds []string
}

// SnapshotProcessCWDs collects the current working directories of readable
// running processes. Uninspectable processes are skipped for advisory size/idle
// reporting (mutation guards still use strict CheckWorktreeProcesses).
func SnapshotProcessCWDs(ctx context.Context) ProcessSnapshot {
	procs, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return ProcessSnapshot{}
	}
	cwds := make([]string, 0, len(procs))
	for _, p := range procs {
		if ctx.Err() != nil {
			break
		}
		cwd, err := p.CwdWithContext(ctx)
		if err != nil || cwd == "" {
			continue
		}
		cwds = append(cwds, cwd)
	}
	return ProcessSnapshot{cwds: cwds}
}

// HasProcessIn reports whether any captured process has its working directory
// at or inside path.
func (s ProcessSnapshot) HasProcessIn(path string) bool {
	for _, cwd := range s.cwds {
		if utils.IsSameOrChildPath(cwd, path) {
			return true
		}
	}
	return false
}

// MeasureDirSize returns the total byte size of regular files under rootPath
// and the newest observed non-Git-admin modification time, traversing through
// os.Root without following symlinks and without double-counting hard-linked
// inodes on Unix. Unreadable subtrees return an error rather than partial
// totals; entries that vanish concurrently during traversal are skipped.
func MeasureDirSize(ctx context.Context, rootPath string) (sizeBytes int64, newestMod time.Time, err error) {
	return measureDirSize(ctx, rootPath, false)
}

// MeasureDirSizeSkippingNestedCheckouts returns the total byte size of regular
// files under rootPath without following symlinks or double-counting hard
// links, skipping rootPath itself or any subdirectory that contains a ".git"
// entry (a nested worktree or repository).
func MeasureDirSizeSkippingNestedCheckouts(ctx context.Context, rootPath string) (int64, error) {
	size, _, err := measureDirSize(ctx, rootPath, true)
	return size, err
}

func measureDirSize(ctx context.Context, rootPath string, skipNestedGit bool) (sizeBytes int64, newestMod time.Time, err error) {
	info, err := os.Lstat(rootPath)
	if err != nil {
		return 0, time.Time{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 0, info.ModTime(), nil
	}
	newestMod = info.ModTime()
	if !info.IsDir() {
		if info.Mode().IsRegular() {
			return info.Size(), newestMod, nil
		}
		return 0, newestMod, nil
	}

	root, err := fslink.OpenRoot(rootPath)
	if err != nil {
		return 0, time.Time{}, err
	}
	defer func() { _ = root.Close() }()

	seen := newInodeTracker()
	size, mod, walkErr := measureRoot(ctx, root, seen, false, skipNestedGit, 0)
	if walkErr != nil {
		return 0, time.Time{}, walkErr
	}
	if mod.After(newestMod) {
		newestMod = mod
	}
	return size, newestMod, nil
}

func measureRoot(
	ctx context.Context,
	root *os.Root,
	seen *inodeTracker,
	inGitAdmin bool,
	skipNestedGit bool,
	depth int,
) (sizeBytes int64, newestMod time.Time, err error) {
	if err := ctx.Err(); err != nil {
		return 0, time.Time{}, err
	}
	if depth > 128 {
		return 0, time.Time{}, errors.New("directory nesting limit exceeded")
	}
	f, err := root.Open(".")
	if err != nil {
		return 0, time.Time{}, err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return 0, time.Time{}, readErr
	}
	if skipNestedGit {
		for _, entry := range entries {
			if strings.EqualFold(entry.Name(), ".git") {
				return 0, time.Time{}, nil
			}
		}
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, time.Time{}, err
		}
		name := entry.Name()
		fi, statErr := root.Lstat(name)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return 0, time.Time{}, statErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			// Never follow symlinks out of or within the worktree.
			continue
		}
		childGitAdmin := inGitAdmin || name == ".git"
		// Exclude Git administrative metadata (.git and its lock files such as
		// .git/kwt-worktree.lock.holder) from idle activity timestamps so
		// listing never resets a main checkout's idle time.
		if !childGitAdmin {
			if mod := fi.ModTime(); mod.After(newestMod) {
				newestMod = mod
			}
		}
		if fi.IsDir() {
			sub, openErr := fslink.OpenRootNoFollow(root, name)
			if errors.Is(openErr, os.ErrNotExist) || errors.Is(openErr, fslink.ErrIsLink) {
				continue
			}
			if openErr != nil {
				return 0, time.Time{}, openErr
			}
			subSize, subMod, subErr := measureRoot(ctx, sub, seen, childGitAdmin, skipNestedGit, depth+1)
			_ = sub.Close()
			if subErr != nil {
				return 0, time.Time{}, subErr
			}
			sizeBytes += subSize
			if !childGitAdmin && subMod.After(newestMod) {
				newestMod = subMod
			}
			continue
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		if seen.alreadyCounted(fi) {
			continue
		}
		sizeBytes += fi.Size()
	}
	return sizeBytes, newestMod, nil
}

// MeasureWorktreeUsage computes disk size, last activity, and idle duration
// for a worktree path using a pre-collected process snapshot.
func MeasureWorktreeUsage(
	ctx context.Context,
	worktreePath string,
	createdAt time.Time,
	hasLiveSession bool,
	procs ProcessSnapshot,
	now time.Time,
) (WorktreeUsage, error) {
	if now.IsZero() {
		now = time.Now()
	}
	sizeBytes, newestMod, err := MeasureDirSize(ctx, worktreePath)
	if err != nil {
		return WorktreeUsage{}, err
	}
	lastActivity := newestMod
	if createdAt.After(lastActivity) {
		lastActivity = createdAt
	}
	active := hasLiveSession || procs.HasProcessIn(worktreePath)
	var idle time.Duration
	if !active && !lastActivity.IsZero() {
		idle = max(0, now.Sub(lastActivity))
	}
	return WorktreeUsage{
		SizeBytes:    sizeBytes,
		LastActivity: lastActivity,
		Idle:         idle,
		Active:       active,
	}, nil
}
