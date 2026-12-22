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
	if len(patterns) == 0 {
		return nil
	}
	// A symlink in the checkout must not send a copy outside it.
	root, err := os.OpenRoot(dstRoot)
	if err != nil {
		return []error{fmt.Errorf("open copy destination %q: %w", dstRoot, err)}
	}
	defer root.Close()

	var errs []error
	for _, pattern := range patterns {
		patternErrs := copyFilesForPattern(fs, srcRoot, root, pattern)
		errs = append(errs, patternErrs...)
	}
	return errs
}

// copyFilesForPattern processes a single glob pattern and copies matching files.
func copyFilesForPattern(fs filesystem.FileSystemInterface, srcRoot string, root *os.Root, pattern string) []error {
	var errs []error

	// matches are relative paths from srcRoot
	matches, err := doublestar.Glob(os.DirFS(srcRoot), pattern)
	if err != nil {
		return []error{fmt.Errorf("invalid glob pattern %q: %w", pattern, err)}
	}

	for _, relPath := range matches {
		// A linked worktree's .git is a file. Writing over it, directly or through
		// a symlink, would point the new checkout at the source's branch and index.
		if isGitPointer(root, relPath) {
			continue
		}
		srcPath := filepath.Join(srcRoot, relPath)
		info, err := fs.Stat(srcPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("stat %q: %w", srcPath, err))
			continue
		}
		if info.IsDir() {
			continue
		}

		if err := copySingleFile(fs, root, srcPath, relPath); err != nil {
			errs = append(errs, err)
		}
	}

	return errs
}

// isGitPointer reports whether writing relPath would replace root's .git.
func isGitPointer(root *os.Root, relPath string) bool {
	pointer, err := root.Stat(".git")
	if err != nil {
		return relPath == ".git"
	}
	dst, err := root.Stat(relPath)
	return err == nil && os.SameFile(pointer, dst)
}

// copySingleFile copies a single file from srcPath to relPath under root.
func copySingleFile(fs filesystem.FileSystemInterface, root *os.Root, srcPath, relPath string) (retErr error) {
	dstPath := filepath.Join(root.Name(), relPath)
	if err := root.MkdirAll(filepath.Dir(relPath), 0755); err != nil {
		return fmt.Errorf("create directory for %q: %w", dstPath, err)
	}

	srcFile, err := fs.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open source file %q: %w", srcPath, err)
	}
	defer func() {
		if closeErr := srcFile.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("close source file %q: %w", srcPath, closeErr)
		}
	}()

	dstFile, err := root.Create(relPath)
	if err != nil {
		return fmt.Errorf("create destination file %q: %w", dstPath, err)
	}
	defer func() {
		if closeErr := dstFile.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("close destination file %q: %w", dstPath, closeErr)
		}
	}()

	if _, err := io.Copy(dstFile, srcFile); err != nil {
		return fmt.Errorf("copy %q to %q: %w", srcPath, dstPath, err)
	}

	return nil
}
