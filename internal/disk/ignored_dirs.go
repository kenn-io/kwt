// Package disk inspects Git-ignored folders across worktrees so users can
// see what takes the most disk space. It never deletes files.
package disk

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
)

// IgnoredDir reports one Git-ignored directory inside a worktree and its size on disk.
type IgnoredDir struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
}

// ListIgnoredDirs returns the largest non-empty Git-ignored directories inside
// worktreePath, sorted by SizeBytes descending then Path ascending, along with
// the total size across all non-empty ignored directories and the count of
// folders omitted by limit (when limit > 0). Nested checkouts inside ignored
// folders are skipped because they have their own worktree entry. It never
// modifies files or runs configured Git filters.
func ListIgnoredDirs(ctx context.Context, worktreePath string, limit int) (dirs []IgnoredDir, totalBytes int64, omitted int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	var collector ignoredDirCollector
	g := git.NewForInventory(ctx, worktreePath, nil)
	err = g.RunToWriterWithEnvironment(
		&collector,
		map[string]string{"LC_ALL": "C"},
		"--no-optional-locks",
		"-c", "core.fsmonitor=",
		"-c", "core.hooksPath=",
		"ls-files",
		"--others",
		"--ignored",
		"--exclude-standard",
		"--directory",
		"-z",
	)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("list ignored directories: %w", err)
	}

	for _, rel := range dropAncestorDirs(collector.dirs) {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		fullPath, ok, checkErr := resolveSafeDir(worktreePath, rel)
		if checkErr != nil {
			return nil, 0, 0, checkErr
		}
		if !ok {
			continue
		}

		size, sizeErr := lifecycle.MeasureDirSizeSkippingNestedCheckouts(ctx, fullPath)
		if errors.Is(sizeErr, os.ErrNotExist) {
			continue
		}
		if sizeErr != nil {
			return nil, 0, 0, fmt.Errorf("measure %s: %w", rel, sizeErr)
		}
		if size == 0 {
			continue
		}
		totalBytes += size
		dirs = append(dirs, IgnoredDir{Path: rel, SizeBytes: size})
	}

	slices.SortFunc(dirs, func(a, b IgnoredDir) int {
		if c := cmp.Compare(b.SizeBytes, a.SizeBytes); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})

	if limit > 0 && len(dirs) > limit {
		omitted = len(dirs) - limit
		dirs = dirs[:limit]
	}
	if dirs == nil {
		dirs = []IgnoredDir{}
	}
	return dirs, totalBytes, omitted, nil
}

// dropAncestorDirs deduplicates directory paths and drops any directory that is
// a strict ancestor of another reported directory. `git ls-files --directory`
// emits a non-ignored wrapper folder alongside its ignored child (for example
// both "web/" and "web/dist/") when the wrapper holds nothing else; keeping the
// child avoids double-counting.
func dropAncestorDirs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	sorted := slices.Clone(raw)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	out := make([]string, 0, len(sorted))
	for i, d := range sorted {
		prefix := d + "/"
		isAncestor := false
		for j := i + 1; j < len(sorted) && strings.HasPrefix(sorted[j], d); j++ {
			if strings.HasPrefix(sorted[j], prefix) {
				isAncestor = true
				break
			}
		}
		if !isAncestor {
			out = append(out, d)
		}
	}
	return out
}

// ignoredDirCollector parses NUL-delimited `git ls-files --directory -z` output
// and records directory entries (paths ending in "/").
type ignoredDirCollector struct {
	buf  []byte
	dirs []string
}

func (c *ignoredDirCollector) Write(p []byte) (int, error) {
	c.buf = append(c.buf, p...)
	consumed := 0
	for {
		idx := bytes.IndexByte(c.buf[consumed:], 0)
		if idx < 0 {
			break
		}
		record := string(c.buf[consumed : consumed+idx])
		consumed += idx + 1
		if strings.HasSuffix(record, "/") {
			c.dirs = append(c.dirs, strings.TrimSuffix(record, "/"))
		}
	}
	if consumed > 0 {
		remaining := len(c.buf) - consumed
		copy(c.buf, c.buf[consumed:])
		c.buf = c.buf[:remaining]
	}
	return len(p), nil
}

// resolveSafeDir verifies that rel is a relative slash-separated path whose
// components inside worktreePath contain no symlinks and terminate at a real
// directory.
func resolveSafeDir(worktreePath, rel string) (string, bool, error) {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) {
		return "", false, nil
	}
	cur := worktreePath
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsRune(seg, '\\') {
			return "", false, nil
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("stat %s: %w", rel, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return "", false, nil
		}
	}
	return cur, true, nil
}
