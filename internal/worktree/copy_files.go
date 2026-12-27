package worktree

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/bmatcuk/doublestar/v4"
	"go.kenn.io/kwt/internal/filesystem"
)

// CopyProtection names what a copy must leave alone.
type CopyProtection struct {
	Worktrees []string // Checkout paths to leave out of the source.
	Tracked   []string // Slash paths Git tracks in the destination.
}

// CopyFilesWithGlob copies regular files from srcRoot to dstRoot, supporting glob patterns and preserving directory structure.
// A matching folder is copied with its contents. The top-level .git is never copied.
// Problems are returned for each pattern or file, but copying continues for all files.
func CopyFilesWithGlob(files filesystem.FileSystemInterface, srcRoot, dstRoot string, patterns []string, protected CopyProtection) []error {
	if len(patterns) == 0 {
		return nil
	}
	// A symlink in the checkout must not send a copy outside it.
	root, err := os.OpenRoot(dstRoot)
	if err != nil {
		return []error{fmt.Errorf("open copy destination %q: %w", dstRoot, err)}
	}
	defer root.Close()

	c := &fileCopier{
		files: files, srcRoot: srcRoot, root: root,
		source:  newCopySource(srcRoot, protected.Worktrees),
		tracked: make(map[string]bool, len(protected.Tracked)),
		visited: map[string]bool{},
		links:   map[string]bool{},
	}
	for _, name := range protected.Tracked {
		c.tracked[name] = true
	}
	// Only a destination that already exists needs these, so most copies never pay for them.
	c.keep = sync.OnceValue(func() []fs.FileInfo {
		var keep []fs.FileInfo
		for _, name := range append([]string{".git"}, protected.Tracked...) {
			if info, err := root.Lstat(filepath.FromSlash(name)); err == nil {
				keep = append(keep, info)
			}
		}
		return keep
	})
	for _, pattern := range patterns {
		c.copyPattern(pattern)
	}
	if len(c.links) > 0 {
		c.errs = append(c.errs, fmt.Errorf("skipped %d links to folders, such as %q; name a link to copy its contents", len(c.links), slices.Min(slices.Collect(maps.Keys(c.links)))))
	}
	return c.errs
}

// copySource is the source checkout without its .git and other worktrees.
// Hidden folders cannot be entered, whatever name or link leads to them.
type copySource struct {
	fs.FS
	root   string
	hidden []fs.FileInfo
	cache  map[string]bool
}

func newCopySource(srcRoot string, worktrees []string) copySource {
	s := copySource{FS: os.DirFS(srcRoot), root: srcRoot, cache: map[string]bool{}}
	own, ownErr := os.Stat(srcRoot)
	for _, name := range append([]string{filepath.Join(srcRoot, ".git")}, worktrees...) {
		info, err := os.Stat(name)
		if err == nil && (ownErr != nil || !os.SameFile(info, own)) {
			s.hidden = append(s.hidden, info)
		}
	}
	return s
}

func (s copySource) hides(name string) bool {
	if name == "." || !fs.ValidPath(name) {
		return false
	}
	if hidden, ok := s.cache[name]; ok {
		return hidden
	}
	hidden := s.hides(path.Dir(name)) || s.leadsToHidden(filepath.Join(s.root, filepath.FromSlash(name)))
	s.cache[name] = hidden
	return hidden
}

// leadsToHidden reports whether file is hidden or is a link to something at or
// below a hidden folder. The caller has checked the folders above file.
func (s copySource) leadsToHidden(file string) bool {
	info, err := os.Lstat(file)
	if err != nil || info.IsDir() || info.Mode().IsRegular() {
		return err == nil && containsFile(s.hidden, info)
	}
	target, err := filepath.EvalSymlinks(file)
	if err != nil {
		return false
	}
	own, ownErr := os.Stat(s.root)
	for {
		info, err := os.Stat(target)
		if err == nil && containsFile(s.hidden, info) {
			return true
		}
		// The checkout itself may lie inside another worktree.
		parent := filepath.Dir(target)
		if parent == target || (err == nil && ownErr == nil && os.SameFile(info, own)) {
			return false
		}
		target = parent
	}
}

func (s copySource) Stat(name string) (fs.FileInfo, error) {
	if s.hides(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return fs.Stat(s.FS, name)
}

func (s copySource) ReadDir(name string) ([]fs.DirEntry, error) {
	if s.hides(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	return fs.ReadDir(s.FS, name)
}

func containsFile(files []fs.FileInfo, file fs.FileInfo) bool {
	return slices.ContainsFunc(files, func(other fs.FileInfo) bool { return os.SameFile(other, file) })
}

type fileCopier struct {
	files   filesystem.FileSystemInterface
	srcRoot string
	root    *os.Root
	source  copySource
	tracked map[string]bool
	keep    func() []fs.FileInfo
	visited map[string]bool
	links   map[string]bool
	errs    []error
}

// copyPattern copies everything a single glob pattern matches.
func (c *fileCopier) copyPattern(pattern string) {
	// Remove the optional root prefix without cleaning any glob components.
	glob := pattern
	if relative, ok := strings.CutPrefix(pattern, "./"); ok && relative != "" && relative != "." {
		glob = relative
	}
	// matches are relative slash paths from srcRoot
	matches, err := doublestar.Glob(c.source, glob, doublestar.WithNoFollow())
	if err != nil {
		c.errs = append(c.errs, fmt.Errorf("invalid glob pattern %q: %w", pattern, err))
		return
	}
	if first, _, _ := strings.Cut(path.Clean(pattern), "/"); len(matches) == 0 && first != ".git" {
		c.errs = append(c.errs, fmt.Errorf("pattern %q matched nothing to copy", pattern))
	}
	for _, match := range matches {
		name := path.Clean(match)
		// Both "link" and "link/**" name the link.
		c.copyPath(name, strings.HasPrefix(glob+"/", name+"/"))
	}
}

// copyPath copies a file, or a folder with its contents. Links between folders
// can form cycles, so it follows one only when a pattern named it.
func (c *fileCopier) copyPath(name string, named bool) {
	if c.visited[name] || c.tracked[name] || c.source.hides(name) {
		return
	}
	srcPath := filepath.Join(c.srcRoot, filepath.FromSlash(name))
	info, err := c.files.Stat(srcPath)
	if err != nil {
		c.visited[name] = true
		c.errs = append(c.errs, fmt.Errorf("stat %q: %w", srcPath, err))
		return
	}
	if info.IsDir() {
		if link, err := fs.Lstat(c.source.FS, name); err == nil && !link.IsDir() && !named && name != "." {
			c.links[name] = true
			return
		}
		delete(c.links, name)
		c.visited[name] = true
		entries, err := c.source.ReadDir(name)
		if err != nil {
			c.errs = append(c.errs, fmt.Errorf("read folder %q: %w", srcPath, err))
		}
		for _, entry := range entries {
			c.copyPath(path.Join(name, entry.Name()), false)
		}
		return
	}
	c.visited[name] = true
	if !info.Mode().IsRegular() {
		// Opening a named pipe would wait for a writer.
		c.errs = append(c.errs, fmt.Errorf("skipped %q: not a regular file", srcPath))
		return
	}
	// A link or a case-insensitive name can lead to a file Git tracks, or to the
	// .git file that ties the new checkout to its own branch and index.
	relPath := filepath.FromSlash(name)
	if dst, err := c.root.Stat(relPath); err == nil && containsFile(c.keep(), dst) {
		return
	}
	if err := copySingleFile(c.files, c.root, srcPath, relPath, info.Mode()); err != nil {
		c.errs = append(c.errs, err)
	}
}

// copyParents creates the missing folders of relDir under root with the access
// of the matching folders above srcDir. The owner can always write to them.
func copyParents(files filesystem.FileSystemInterface, root *os.Root, srcDir, relDir string) error {
	if info, err := root.Stat(relDir); err == nil && info.IsDir() {
		return nil
	}
	if err := copyParents(files, root, filepath.Dir(srcDir), filepath.Dir(relDir)); err != nil {
		return err
	}
	info, err := files.Stat(srcDir)
	if err != nil {
		return err
	}
	return root.Mkdir(relDir, info.Mode().Perm()|0700)
}

// copySingleFile copies a single file from srcPath to relPath under root. A new
// file gets no more access than mode gives, except that the owner can edit it.
func copySingleFile(files filesystem.FileSystemInterface, root *os.Root, srcPath, relPath string, mode fs.FileMode) (retErr error) {
	dstPath := filepath.Join(root.Name(), relPath)
	if err := copyParents(files, root, filepath.Dir(srcPath), filepath.Dir(relPath)); err != nil {
		return fmt.Errorf("create directory for %q: %w", dstPath, err)
	}

	srcFile, err := files.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open source file %q: %w", srcPath, err)
	}
	defer func() {
		if closeErr := srcFile.Close(); closeErr != nil && retErr == nil {
			retErr = fmt.Errorf("close source file %q: %w", srcPath, closeErr)
		}
	}()

	dstFile, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm()|0600)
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
