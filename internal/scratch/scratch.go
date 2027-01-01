// Package scratch manages owner-private per-worktree scratch directories
// stored outside the checkout at <KWT_HOME>/scratch/<generation>.
package scratch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/safefileio"
	shared "go.kenn.io/kwt/worktree"
)

// EnvVar is the environment variable passed to setup commands, launched
// sessions/panes, and `kwt exec` pointing at the worktree's managed scratch
// directory outside the checkout.
const EnvVar = "KWT_SCRATCH_DIR"

// Dir returns the deterministic per-worktree scratch directory path under
// <home>/scratch/<generation>.
func Dir(home, generation string) (string, error) {
	if home == "" {
		return "", errors.New("kwt home is required for scratch directory")
	}
	if err := shared.ValidateWorktreeGeneration(generation); err != nil {
		return "", fmt.Errorf("scratch directory requires valid worktree generation: %w", err)
	}
	return filepath.Join(home, "scratch", generation), nil
}

// EnsureDir creates (if absent) and returns the owner-private per-worktree
// scratch directory <home>/scratch/<generation>, refusing symlinks.
func EnsureDir(home, generation string) (string, error) {
	dir, err := Dir(home, generation)
	if err != nil {
		return "", err
	}
	scratchParent := filepath.Dir(dir)
	if err := safefileio.EnsurePrivateDir(scratchParent); err != nil {
		return "", fmt.Errorf("prepare scratch parent directory: %w", err)
	}
	if err := safefileio.EnsurePrivateDir(dir); err != nil {
		return "", fmt.Errorf("prepare worktree scratch directory: %w", err)
	}
	return dir, nil
}

// RemoveDir deletes <home>/scratch/<generation> safely through os.Root without
// following symlinks, making read-only subdirectories (such as Go's 0555 module
// cache) owner-writable first so private caches are completely removed. Missing
// directories return nil; symlinks and non-directories fail.
func RemoveDir(home, generation string) error {
	if home == "" || shared.ValidateWorktreeGeneration(generation) != nil {
		return nil
	}
	parent := filepath.Join(home, "scratch")
	root, err := fslink.OpenRoot(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open scratch root %s: %w", parent, err)
	}
	defer func() { _ = root.Close() }()

	info, err := root.Lstat(generation)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect scratch directory %s: %w", generation, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to remove symlink scratch path %s", filepath.Join(parent, generation))
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing to remove non-directory scratch path %s", filepath.Join(parent, generation))
	}

	// Make read-only directories (e.g. GOMODCACHE 0555 dirs) owner-writable
	// strictly through non-symlink os.Root handles before RemoveAll.
	if subRoot, openErr := fslink.OpenRootNoFollow(root, generation); openErr == nil {
		_ = root.Chmod(generation, info.Mode().Perm()|0o700)
		makeRootDirsWritable(subRoot, 0)
		_ = subRoot.Close()
	}

	if err := root.RemoveAll(generation); err != nil {
		return fmt.Errorf("remove worktree scratch directory %s: %w", filepath.Join(parent, generation), err)
	}
	return nil
}

func makeRootDirsWritable(root *os.Root, depth int) {
	if depth > 64 {
		return
	}
	f, err := root.Open(".")
	if err != nil {
		return
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if info, statErr := root.Lstat(name); statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			if info.Mode().Perm()&0o200 == 0 {
				_ = root.Chmod(name, info.Mode().Perm()|0o700)
			}
		}
		if sub, openErr := fslink.OpenRootNoFollow(root, name); openErr == nil {
			makeRootDirsWritable(sub, depth+1)
			_ = sub.Close()
		}
	}
}

// InspectDir reports whether <home>/scratch/<generation> exists and its
// symlink-safe byte size for removal previews.
func InspectDir(ctx context.Context, home, generation string) (dir string, exists bool, sizeBytes int64, err error) {
	dir, err = Dir(home, generation)
	if err != nil {
		return "", false, 0, err
	}
	info, statErr := os.Lstat(dir)
	if errors.Is(statErr, os.ErrNotExist) {
		return dir, false, 0, nil
	}
	if statErr != nil {
		return dir, false, 0, statErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return dir, false, 0, nil
	}
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		fi, infoErr := d.Info()
		if infoErr == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
		return nil
	})
	return dir, true, total, nil
}

// FormatBytes formats a non-negative byte size compactly for dry-run previews.
func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	suffixes := [...]string{"KB", "MB", "GB", "TB", "PB"}
	val := float64(n) / float64(div)
	if val >= 100 {
		return fmt.Sprintf("%.0f %s", val, suffixes[exp])
	}
	return fmt.Sprintf("%.1f %s", val, suffixes[exp])
}
