package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

type take struct {
	path string
	disk bool
}

func overlaps(a, b string) bool {
	return a == "" || b == "" || a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func parseTakes(specs []string) ([]take, error) {
	var takes []take
	for _, spec := range specs {
		source, p, ok := strings.Cut(spec, ":")
		if !ok || (source != "" && source != ".") || strings.ContainsAny(p, "\x00\\") ||
			(p != "" && (path.Clean(p) != p || p == "." || !filepath.IsLocal(p))) {
			return nil, fmt.Errorf("invalid --take %q: expected :PATH or .:PATH with a normalized repository-relative path", spec)
		}
		for _, prev := range takes {
			if overlaps(prev.path, p) {
				return nil, fmt.Errorf("overlapping --take paths %q and %q", prev.path, p)
			}
		}
		takes = append(takes, take{path: p, disk: source == "."})
	}
	return takes, nil
}

func (m *Manager) takeCopyMatches() ([]string, error) {
	if len(m.config.RepositorySettings) == 0 {
		return nil, nil
	}
	root, err := m.git.GetMainRepositoryPath()
	if err != nil {
		return nil, err
	}
	setting := findRepoSetting(m.config.RepositorySettings, root)
	if setting == nil {
		return nil, nil
	}
	var files []string
	for _, pattern := range setting.CopyFiles {
		matches, err := copyFileMatches(root, pattern)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[kwt] file copy error: invalid glob pattern %q: %v\n", pattern, err)
			continue
		}
		files = append(files, matches...)
	}
	return files, nil
}

// Git parses alternates as a path list; C-style quoting protects separators.
func quoteAlternate(p string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '\\' || c == '"':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 32 || c == 127:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// privateGitEnv isolates index and object writes while allowing reads from the repository.
func privateGitEnv(g *git.Git, root, dir, index string) (map[string]string, error) {
	objects, err := g.RunCommand("rev-parse", "--git-path", "objects")
	if err != nil {
		return nil, err
	}
	objects = strings.TrimSuffix(objects, "\n")
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(root, objects)
	}
	privateObjects := filepath.Join(dir, "objects")
	if err := os.MkdirAll(privateObjects, 0700); err != nil {
		return nil, err
	}
	return map[string]string{"GIT_INDEX_FILE": filepath.Join(dir, index), "GIT_OBJECT_DIRECTORY": privateObjects, "GIT_ALTERNATE_OBJECT_DIRECTORIES": quoteAlternate(objects)}, nil
}

// Hidden entries can silently exclude disk edits from a diff or git add.
func hiddenIndexEntry(flags []byte) string {
	for entry := range bytes.SplitSeq(flags, []byte{0}) {
		if len(entry) >= 3 && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return string(entry[2:])
		}
	}
	return ""
}

func checkUnmergedIndex(run func(...string) ([]byte, error)) error {
	unmerged, err := run("ls-files", "-u", "-z")
	if err != nil {
		return err
	}
	if len(unmerged) > 0 {
		return errors.New("cannot use an index with unmerged entries")
	}
	return nil
}

type takeSnapshot struct {
	head, selected string
	entries        map[string]bool
	symlinks       map[string]bool
}

// Capture through a private index. Updating only the disk selections there
// lets one Git patch carry both sources, including binary and mode changes.
func captureTakes(ctx context.Context, root, dir string, takes []take, copies []string, patch string, cfg *models.Config) (takeSnapshot, error) {
	var snap takeSnapshot
	g := git.NewForInventory(ctx, root, credentials.ProtectedNames(cfg))
	head, err := g.RunWithContext(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return snap, err
	}
	snap.head = strings.TrimSpace(head)
	index, err := g.RunWithContext(ctx, "rev-parse", "--git-path", "index")
	if err != nil {
		return snap, err
	}
	src := strings.TrimSuffix(index, "\n")
	if !filepath.IsAbs(src) {
		src = filepath.Join(root, src)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return snap, err
	}
	tmp := filepath.Join(dir, "index")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return snap, err
	}
	env, err := privateGitEnv(g, root, dir, "index")
	if err != nil {
		return snap, err
	}
	env["GIT_LITERAL_PATHSPECS"] = "1"
	env["GIT_DIFF_OPTS"] = ""
	run := func(args ...string) ([]byte, error) { return g.RunBytesWithEnvironment(env, args...) }
	large := func(args ...string) ([]byte, error) {
		f, err := os.CreateTemp(dir, "git-output-")
		if err != nil {
			return nil, err
		}
		defer os.Remove(f.Name())
		err = g.RunToWriterWithEnvironment(f, env, args...)
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return os.ReadFile(f.Name())
	}
	if err := checkUnmergedIndex(large); err != nil {
		return snap, fmt.Errorf("--take %w", err)
	}
	tree, err := run("write-tree")
	if err != nil {
		return snap, err
	}
	indexTree := strings.TrimSpace(string(tree))
	var paths, disk []string
	for _, sel := range takes {
		p := sel.path
		if p == "" {
			p = "."
		}
		paths = append(paths, p)
		if !sel.disk {
			continue
		}
		// A staged deletion may be absent from both the index and disk.
		// Git add would reject its pathspec even though HEAD contains it.
		if _, err := os.Lstat(filepath.Join(root, p)); os.IsNotExist(err) {
			if _, err := run("rev-parse", "--verify", indexTree+":"+p); err != nil {
				continue
			}
		}
		disk = append(disk, p)
	}
	selectedTree := indexTree
	if len(disk) > 0 {
		flags, err := large(append([]string{"ls-files", "-v", "-z", "--"}, disk...)...)
		if err != nil {
			return snap, err
		}
		if name := hiddenIndexEntry(flags); name != "" {
			return snap, fmt.Errorf("--take disk selection has an assume-unchanged or skip-worktree entry: %s", name)
		}
		if _, err := run(append([]string{"add", "-A", "--"}, disk...)...); err != nil {
			return snap, err
		}
		tree, err = run("write-tree")
		if err != nil {
			return snap, err
		}
		selectedTree = strings.TrimSpace(string(tree))
	}

	// Compare selected entries including their modes, while allowing unrelated index changes.
	for _, p := range paths {
		if p == "." {
			snap.selected += selectedTree + "\x00"
			continue
		}
		entry, err := run("ls-tree", "-z", selectedTree, "--", p)
		if err != nil {
			return snap, err
		}
		snap.selected += string(entry) + "\x00"
	}
	// Enumerate trees once for conflict checks and submodule boundaries.
	entries := map[string]bool{}
	submodules := map[string]bool{}
	symlinks := map[string]bool{}
	for _, rev := range []string{snap.head, selectedTree} {
		listing, err := large("ls-tree", "-r", "-z", rev)
		if err != nil {
			return snap, err
		}
		for _, record := range strings.Split(string(listing), "\x00") {
			metadata, name, ok := strings.Cut(record, "\t")
			if !ok {
				continue
			}
			entries[name] = true
			if strings.HasPrefix(metadata, "120000 ") {
				symlinks[name] = true
			}
			if strings.HasPrefix(metadata, "160000 ") {
				submodules[name] = true
			}
		}
	}
	snap.entries = entries
	snap.symlinks = symlinks
	if len(disk) > 0 && len(submodules) > 0 {
		status, err := large(append([]string{"status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=no", "--ignore-submodules=none", "--"}, disk...)...)
		if err != nil {
			return snap, err
		}
		for _, record := range strings.Split(string(status), "\x00") {
			if len(record) >= 4 && submodules[record[3:]] {
				return snap, fmt.Errorf("--take cannot carry changes in submodule %q", record[3:])
			}
		}
	}

	for _, p := range paths {
		if p == "." {
			continue
		}
		if _, err := run("rev-parse", "--verify", selectedTree+":"+p); err != nil {
			if _, err := run("rev-parse", "--verify", snap.head+":"+p); err != nil {
				return snap, fmt.Errorf("--take path %q absent from source and HEAD", p)
			}
		}
	}
	for _, file := range copies {
		for _, sel := range takes {
			if overlaps(filepath.ToSlash(file), sel.path) && entries[filepath.ToSlash(file)] {
				return snap, fmt.Errorf("copy_files match %q conflicts with --take %q", file, sel.path)
			}
		}
	}
	raw, err := large(append([]string{"diff-tree", "-r", "--raw", "-z", "--no-renames", snap.head, selectedTree, "--"}, paths...)...)
	if err != nil {
		return snap, err
	}
	records := strings.Split(string(raw), "\x00")
	for i := 0; i+1 < len(records); i += 2 {
		fields := strings.Fields(records[i])
		if len(fields) >= 2 && (fields[0] == ":160000" || fields[1] == "160000") {
			return snap, errors.New("--take cannot carry submodule commit changes")
		}
	}

	if patch != "" {
		// Write directly to the file so binary patches bypass the Git output limit.
		args := []string{"diff-tree", "-r", "--binary", "--full-index", "--no-renames", "--unified=3",
			"--output=" + patch, snap.head, selectedTree, "--"}
		_, err = run(append(args, paths...)...)
	}
	return snap, err
}

func (m *Manager) createWithTakes(ctx context.Context, opts CreateOptions) (shared.CreateResult, []string, error) {
	var result shared.CreateResult
	takes, err := parseTakes(opts.Takes)
	if err != nil {
		return result, nil, err
	}
	copies, err := m.takeCopyMatches()
	if err != nil {
		return result, nil, err
	}
	root, err := m.git.GetRepositoryPath()
	if err != nil {
		return result, nil, err
	}
	dir, err := os.MkdirTemp("", "kwt-take-")
	if err != nil {
		return result, nil, err
	}
	defer os.RemoveAll(dir)
	patch := filepath.Join(dir, "changes.patch")
	before, err := captureTakes(ctx, root, dir, takes, copies, patch, m.config)
	if err != nil {
		return result, nil, fmt.Errorf("capture --take: %w", err)
	}
	opts.baseRef, opts.RequireGeneration = before.head, true
	result, err = m.createGit(ctx, opts)
	if err != nil {
		return result, nil, err
	}
	copies, err = m.applyTakes(ctx, root, result.Path, patch, takes, before)
	if err == nil {
		return result, copies, nil
	}
	// A canceled transfer must still clean up the acquired checkout.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, cleanupErr := result.Rollback(cleanup, managed.RollbackFreshOwned)
	if cleanupErr != nil {
		return result, nil, errors.Join(err, fmt.Errorf("remove incomplete worktree: %w", cleanupErr))
	}
	return shared.CreateResult{}, nil, fmt.Errorf("apply --take: %w", err)
}

func (m *Manager) applyTakes(ctx context.Context, root, dst, patch string, takes []take, before takeSnapshot) ([]string, error) {
	copies, err := m.takeCopyMatches()
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(patch)
	if err != nil {
		return nil, err
	}
	if info.Size() > 0 {
		g := git.NewForInventory(ctx, dst, credentials.ProtectedNames(m.config))
		indexPath, err := g.RunWithContext(ctx, "rev-parse", "--git-path", "index")
		if err != nil {
			return nil, err
		}
		indexPath = strings.TrimSuffix(indexPath, "\n")
		if !filepath.IsAbs(indexPath) {
			indexPath = filepath.Join(dst, indexPath)
		}
		data, err := os.ReadFile(indexPath)
		if err != nil {
			return nil, err
		}
		privateIndex := filepath.Join(filepath.Dir(patch), "destination-index")
		if err := os.WriteFile(privateIndex, data, 0600); err != nil {
			return nil, err
		}
		env, err := privateGitEnv(g, dst, filepath.Dir(patch), "destination-index")
		if err != nil {
			return nil, err
		}
		env["GIT_LITERAL_PATHSPECS"] = "1"
		run := func(args ...string) ([]byte, error) { return g.RunBytesWithEnvironment(env, args...) }
		if _, err := run("apply", "--cached", "--binary", "--whitespace=nowarn", patch); err != nil {
			return nil, err
		}
		tree, err := run("write-tree")
		if err != nil {
			return nil, err
		}
		// Start from the real checkout index so read-tree refuses to overwrite dirty files.
		if err := os.WriteFile(privateIndex, data, 0600); err != nil {
			return nil, err
		}
		if _, err := run("read-tree", "-m", "-u", before.head, strings.TrimSpace(string(tree))); err != nil {
			return nil, err
		}
	}
	resolvedRoot, err := filepath.EvalSymlinks(dst)
	if err != nil {
		return nil, err
	}
	aliases := newTakeAliasIndex(before.entries, takes)
	// Selected symlinks may resolve to a differently named copy destination.
	for name := range before.symlinks {
		for _, sel := range takes {
			if !overlaps(name, sel.path) {
				continue
			}
			resolved, err := resolveCopyPath(filepath.Join(resolvedRoot, filepath.FromSlash(name)))
			if err == nil {
				rel, err := filepath.Rel(resolvedRoot, resolved)
				if err == nil && filepath.IsLocal(rel) {
					key := takeAliasKey(filepath.ToSlash(rel))
					aliases[key] = append(aliases[key], name)
				}
			}
			break
		}
	}
	for _, file := range copies {
		copyPath := filepath.Join(resolvedRoot, file)
		resolved, err := resolveCopyPath(copyPath)
		if err != nil {
			return nil, fmt.Errorf("resolve copy_files destination %q: %w", file, err)
		}
		rel, err := filepath.Rel(resolvedRoot, resolved)
		if err != nil || (rel != "." && !filepath.IsLocal(rel)) {
			return nil, fmt.Errorf("copy_files destination %q escapes worktree", file)
		}
		for _, name := range aliases.candidates(filepath.ToSlash(rel)) {
			if sameFileAncestor(filepath.Join(dst, filepath.FromSlash(name)), resolved) {
				for _, sel := range takes {
					if overlaps(name, sel.path) {
						return nil, fmt.Errorf("copy_files match %q conflicts with --take %q", file, sel.path)
					}
				}
			}
		}
		if resolved == copyPath {
			continue
		}
		for _, sel := range takes {
			selected, err := resolveCopyPath(filepath.Join(dst, filepath.FromSlash(sel.path)))
			if err != nil {
				return nil, err
			}
			rel, err := filepath.Rel(selected, resolved)
			if err == nil && (rel == "." || filepath.IsLocal(rel)) {
				return nil, fmt.Errorf("copy_files match %q conflicts with --take %q", file, sel.path)
			}
		}
	}
	after, err := captureTakes(ctx, root, filepath.Dir(patch), takes, copies, "", m.config)
	if err != nil {
		return nil, err
	}
	if before.head != after.head || before.selected != after.selected {
		return nil, errors.New("--take input changed during creation")
	}
	return copies, ctx.Err()
}

// takeAliasIndex narrows disk identity checks to selected names with a matching spelling.
type takeAliasIndex map[string][]string

func takeAliasKey(name string) string {
	return norm.NFD.String(cases.Fold().String(norm.NFD.String(name)))
}

func newTakeAliasIndex(entries map[string]bool, takes []take) takeAliasIndex {
	index := make(takeAliasIndex)
	for name := range entries {
		for _, sel := range takes {
			if overlaps(name, sel.path) {
				key := takeAliasKey(name)
				index[key] = append(index[key], name)
				break
			}
		}
	}
	return index
}

func (index takeAliasIndex) candidates(target string) []string {
	var names []string
	for p := target; p != "." && p != ""; p = path.Dir(p) {
		names = append(names, index[takeAliasKey(p)]...)
	}
	return names
}

// sameFileAncestor catches alternate spellings on case-insensitive filesystems.
func sameFileAncestor(selected, target string) bool {
	info, err := os.Stat(selected)
	if err != nil {
		return false
	}
	for p := target; ; p = filepath.Dir(p) {
		other, err := os.Stat(p)
		if err == nil && os.SameFile(info, other) {
			return true
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

// Resolve existing symlinks, including parent directories, even for missing leaves.
func resolveCopyPath(p string) (string, error) {
	links := 0
	return resolveCopyPathDepth(p, &links)
}

func resolveCopyPathDepth(p string, links *int) (string, error) {
	parent := filepath.Dir(p)
	if parent == p {
		return p, nil
	}
	resolved, err := resolveCopyPathDepth(parent, links)
	if err != nil {
		return "", err
	}
	p = filepath.Join(resolved, filepath.Base(p))
	info, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return p, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return p, nil
	}
	*links++
	if *links > 40 {
		return "", fmt.Errorf("too many symlinks in %q", p)
	}
	target, err := os.Readlink(p)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(resolved, target)
	}
	return resolveCopyPathDepth(filepath.Clean(target), links)
}
