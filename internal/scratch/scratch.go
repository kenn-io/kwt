// Package scratch manages owner-private per-worktree scratch directories
// stored outside the checkout at <KWT_HOME>/scratch/<generation>.
package scratch

import (
	"context"
	"errors"
	"fmt"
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
// cache) owner-writable through verified directory handles before removal and
// verifying directory identity right before RemoveAll. Missing directories
// return nil; symlinks and non-directories fail.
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

	// Open the target directory strictly without following symlinks and make
	// read-only subdirectories (e.g. GOMODCACHE 0555 dirs) owner-writable
	// strictly through verified os.Root handles.
	subRoot, openErr := fslink.OpenRootNoFollow(root, generation)
	if errors.Is(openErr, os.ErrNotExist) {
		return nil
	}
	if openErr != nil {
		return fmt.Errorf("open scratch directory %s without following symlinks: %w", filepath.Join(parent, generation), openErr)
	}
	if subInfo, statErr := subRoot.Stat("."); statErr != nil || !os.SameFile(info, subInfo) {
		_ = subRoot.Close()
		return fmt.Errorf("scratch directory %s changed before removal", filepath.Join(parent, generation))
	}
	if info.Mode().Perm()&0o200 == 0 {
		if chmodErr := subRoot.Chmod(".", info.Mode().Perm()|0o700); chmodErr != nil {
			_ = subRoot.Close()
			return fmt.Errorf("make scratch directory %s writable: %w", filepath.Join(parent, generation), chmodErr)
		}
	}
	if chmodErr := makeRootDirsWritable(subRoot); chmodErr != nil {
		_ = subRoot.Close()
		return fmt.Errorf("prepare scratch directory %s for removal: %w", filepath.Join(parent, generation), chmodErr)
	}
	_ = subRoot.Close()

	// Re-verify the entry at generation is still the exact same directory right
	// before RemoveAll.
	reInfo, reErr := root.Lstat(generation)
	if errors.Is(reErr, os.ErrNotExist) {
		return nil
	}
	if reErr != nil || reInfo.Mode()&os.ModeSymlink != 0 || !reInfo.IsDir() || !os.SameFile(info, reInfo) {
		return fmt.Errorf("scratch directory %s changed before removal", filepath.Join(parent, generation))
	}

	if err := root.RemoveAll(generation); err != nil {
		return fmt.Errorf("remove worktree scratch directory %s: %w", filepath.Join(parent, generation), err)
	}
	return nil
}

func makeRootDirsWritable(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return readErr
	}
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		name := entry.Name()
		sub, openErr := fslink.OpenRootNoFollow(root, name)
		if errors.Is(openErr, os.ErrNotExist) || errors.Is(openErr, fslink.ErrIsLink) {
			continue
		}
		if openErr != nil {
			return openErr
		}
		if subInfo, statErr := sub.Stat("."); statErr == nil && subInfo.IsDir() && subInfo.Mode().Perm()&0o200 == 0 {
			if chmodErr := sub.Chmod(".", subInfo.Mode().Perm()|0o700); chmodErr != nil {
				_ = sub.Close()
				return chmodErr
			}
		}
		subErr := makeRootDirsWritable(sub)
		_ = sub.Close()
		if subErr != nil {
			return subErr
		}
	}
	return nil
}

// InspectDir reports whether <home>/scratch/<generation> exists and its
// symlink-safe byte size for removal previews, using the exact same rooted
// no-follow traversal as RemoveDir.
func InspectDir(ctx context.Context, home, generation string) (dir string, exists bool, sizeBytes int64, err error) {
	dir, err = Dir(home, generation)
	if err != nil {
		return "", false, 0, err
	}
	parent := filepath.Join(home, "scratch")
	root, openErr := fslink.OpenRoot(parent)
	if errors.Is(openErr, os.ErrNotExist) {
		return dir, false, 0, nil
	}
	if openErr != nil {
		return dir, false, 0, openErr
	}
	defer func() { _ = root.Close() }()

	info, statErr := root.Lstat(generation)
	if errors.Is(statErr, os.ErrNotExist) {
		return dir, false, 0, nil
	}
	if statErr != nil {
		return dir, false, 0, statErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return dir, false, 0, nil
	}
	subRoot, subErr := fslink.OpenRootNoFollow(root, generation)
	if errors.Is(subErr, os.ErrNotExist) || errors.Is(subErr, fslink.ErrIsLink) {
		return dir, false, 0, nil
	}
	if subErr != nil {
		return dir, false, 0, subErr
	}
	defer func() { _ = subRoot.Close() }()

	total, measureErr := measureRootBytes(ctx, subRoot)
	if measureErr != nil {
		return dir, false, 0, measureErr
	}
	return dir, true, total, nil
}

func measureRootBytes(ctx context.Context, root *os.Root) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	entries, readErr := f.ReadDir(-1)
	_ = f.Close()
	if readErr != nil {
		return 0, readErr
	}
	var total int64
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		name := entry.Name()
		fi, statErr := root.Lstat(name)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return 0, statErr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if fi.IsDir() {
			sub, openErr := fslink.OpenRootNoFollow(root, name)
			if errors.Is(openErr, os.ErrNotExist) || errors.Is(openErr, fslink.ErrIsLink) {
				continue
			}
			if openErr != nil {
				return 0, openErr
			}
			subTotal, subErr := measureRootBytes(ctx, sub)
			_ = sub.Close()
			if subErr != nil {
				return 0, subErr
			}
			total += subTotal
			continue
		}
		if fi.Mode().IsRegular() {
			total += fi.Size()
		}
	}
	return total, nil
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
