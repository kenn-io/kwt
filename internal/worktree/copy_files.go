package worktree

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/bmatcuk/doublestar/v4"
	"go.kenn.io/kwt/internal/filesystem"
)

// CopyFilesWithGlob copies files from srcRoot to dstRoot, supporting glob patterns and preserving directory structure.
// Errors are returned for each failed copy, but copying continues for all files.
func CopyFilesWithGlob(fs filesystem.FileSystemInterface, srcRoot, dstRoot string, patterns []string) []error {
	var errs []error
	for _, pattern := range patterns {
		patternErrs := copyFilesForPattern(fs, srcRoot, dstRoot, pattern)
		errs = append(errs, patternErrs...)
	}
	return errs
}

func copyFileMatches(srcRoot, pattern string) ([]string, error) {
	return doublestar.Glob(os.DirFS(srcRoot), pattern)
}

// copyFilesForPattern processes a single glob pattern and copies matching files.
func copyFilesForPattern(fs filesystem.FileSystemInterface, srcRoot, dstRoot, pattern string) []error {
	// matches are relative paths from srcRoot
	matches, err := copyFileMatches(srcRoot, pattern)
	if err != nil {
		return []error{fmt.Errorf("invalid glob pattern %q: %w", pattern, err)}
	}

	return copyFileMatchesTo(fs, srcRoot, dstRoot, matches)
}

func copyFileMatchesTo(fs filesystem.FileSystemInterface, srcRoot, dstRoot string, matches []string) []error {
	var errs []error
	for _, relPath := range matches {
		srcPath := filepath.Join(srcRoot, relPath)
		info, err := fs.Stat(srcPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %q: %w", srcPath, err))
			continue
		}
		if info.IsDir() {
			continue
		}

		if err := copySingleFile(fs, srcRoot, dstRoot, srcPath); err != nil {
			errs = append(errs, err)
		}
	}

	return errs
}

// copyFileMatchesInRoot confines --take copies even if a destination symlink changes after preflight.
func copyFileMatchesInRoot(srcRoot, dstRoot string, matches []string) []error {
	root, err := os.OpenRoot(dstRoot)
	if err != nil {
		return []error{fmt.Errorf("open copy destination %q: %w", dstRoot, err)}
	}
	defer root.Close()
	var errs []error
	for _, relPath := range matches {
		srcPath := filepath.Join(srcRoot, relPath)
		info, err := os.Stat(srcPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %q: %w", srcPath, err))
			continue
		}
		if info.IsDir() {
			continue
		}
		if err := copyFileInRoot(root, srcPath, relPath); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func copyFileInRoot(root *os.Root, srcPath, relPath string) error {
	if err := root.MkdirAll(filepath.Dir(relPath), 0755); err != nil {
		return fmt.Errorf("create directory for %q: %w", relPath, err)
	}
	return copyFileStream(srcPath, relPath,
		func() (io.ReadCloser, error) { return os.Open(srcPath) },
		func() (io.WriteCloser, error) {
			return root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0666)
		})
}

// copySingleFile copies a single file from srcPath to the corresponding path under dstRoot.
func copySingleFile(fs filesystem.FileSystemInterface, srcRoot, dstRoot, srcPath string) error {
	relPath, err := filepath.Rel(srcRoot, srcPath)
	if err != nil {
		return fmt.Errorf("compute relative path for %q: %w", srcPath, err)
	}

	dstPath := filepath.Join(dstRoot, relPath)
	if err := fs.MkdirAll(filepath.Dir(dstPath), 0755); err != nil {
		return fmt.Errorf("create directory for %q: %w", dstPath, err)
	}
	return copyFileStream(srcPath, dstPath,
		func() (io.ReadCloser, error) { return fs.Open(srcPath) },
		func() (io.WriteCloser, error) { return fs.Create(dstPath) })
}

func copyFileStream(srcPath, dstPath string, openSrc func() (io.ReadCloser, error), openDst func() (io.WriteCloser, error)) (retErr error) {
	src, err := openSrc()
	if err != nil {
		return fmt.Errorf("open source file %q: %w", srcPath, err)
	}
	defer func() {
		if err := src.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("close source file %q: %w", srcPath, err)
		}
	}()
	dst, err := openDst()
	if err != nil {
		return fmt.Errorf("create destination file %q: %w", dstPath, err)
	}
	defer func() {
		if err := dst.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("close destination file %q: %w", dstPath, err)
		}
	}()
	if _, err := io.Copy(dst, src); err != nil {
		return fmt.Errorf("copy %q to %q: %w", srcPath, dstPath, err)
	}
	return nil
}
