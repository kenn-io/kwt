package lifecycle

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/shirou/gopsutil/v4/process"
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

// MeasureDirSize returns the total byte size of regular files under root and
// the newest observed modification time, without following symlinks and without
// double-counting hard-linked inodes on Unix.
func MeasureDirSize(ctx context.Context, root string) (sizeBytes int64, newestMod time.Time, err error) {
	info, err := os.Lstat(root)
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

	seen := newInodeTracker()
	walkErr := filepath.WalkDir(root, func(_ string, d fs.DirEntry, entryErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entryErr != nil {
			if os.IsNotExist(entryErr) || os.IsPermission(entryErr) {
				return nil
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			// Never follow symlinks out of or within the worktree.
			return nil
		}
		fi, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		if mod := fi.ModTime(); mod.After(newestMod) {
			newestMod = mod
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		if seen.alreadyCounted(fi) {
			return nil
		}
		sizeBytes += fi.Size()
		return nil
	})
	return sizeBytes, newestMod, walkErr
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
