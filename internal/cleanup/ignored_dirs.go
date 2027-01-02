// Package cleanup inspects Git-ignored folders across worktrees so users can
// see what takes the most disk space. It never deletes files.
package cleanup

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
// folders omitted by limit (when limit > 0). It never modifies or deletes files.
func ListIgnoredDirs(ctx context.Context, worktreePath string, limit int) (dirs []IgnoredDir, totalBytes int64, omitted int, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	var collector ignoredDirCollector
	g := git.NewWithContext(ctx, worktreePath)
	err = g.RunToWriterWithEnvironment(
		&collector,
		map[string]string{"LC_ALL": "C"},
		"--no-optional-locks",
		"-c", "core.fsmonitor=",
		"-c", "core.hooksPath=",
		"status",
		"--porcelain=v1",
		"--ignored=matching",
		"-unormal",
		"--ignore-submodules=all",
		"-z",
	)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("list ignored directories: %w", err)
	}

	seen := make(map[string]struct{}, len(collector.dirs))
	for _, rel := range collector.dirs {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}

		fullPath, ok, checkErr := resolveSafeDir(worktreePath, rel)
		if checkErr != nil {
			return nil, 0, 0, checkErr
		}
		if !ok {
			continue
		}

		size, _, sizeErr := lifecycle.MeasureDirSize(ctx, fullPath)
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

// ignoredDirCollector parses NUL-delimited `git status --porcelain=v1 -z` output
// and records ignored directory paths (entries starting with "!! " and ending in "/").
type ignoredDirCollector struct {
	buf      []byte
	skipNext bool
	dirs     []string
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
		if c.skipNext {
			c.skipNext = false
			continue
		}
		if len(record) < 4 || record[2] != ' ' {
			continue
		}
		x, y := record[0], record[1]
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			// Porcelain v1 -z emits a second NUL-terminated token for the source path.
			c.skipNext = true
			continue
		}
		if x == '!' && y == '!' {
			path := record[3:]
			if strings.HasSuffix(path, "/") {
				c.dirs = append(c.dirs, strings.TrimSuffix(path, "/"))
			}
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
