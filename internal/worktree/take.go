package worktree

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/command"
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

// copyIndex keeps the index's modification time. Git compares it with each
// entry's time to notice a file that was rewritten just after it was staged; a
// newer copy would make Git treat that file as unchanged.
func copyIndex(src, dst string) error {
	// Read the time first: if Git replaces src meanwhile, an older time is safe.
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, 0600); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// Capture through a private index. Updating only the disk selections there
// lets one Git patch carry both sources, including binary and mode changes.
// It returns the commit the patch applies to.
func captureTakes(ctx context.Context, root, dir string, takes []take, patch string, protectedNames []string) (string, error) {
	g := git.NewWithoutCredentials(ctx, root, protectedNames)
	head, err := g.RunWithContext(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	head = strings.TrimSpace(head)
	index, err := g.RunWithContext(ctx, "rev-parse", "--git-path", "index")
	if err != nil {
		return "", err
	}
	src := strings.TrimSuffix(index, "\n")
	if !filepath.IsAbs(src) {
		src = filepath.Join(root, src)
	}
	tmp := filepath.Join(dir, "index")
	if err := copyIndex(src, tmp); err != nil {
		return "", err
	}
	objects, err := g.RunWithContext(ctx, "rev-parse", "--git-path", "objects")
	if err != nil {
		return "", err
	}
	objects = strings.TrimSpace(objects)
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(root, objects)
	}
	privateObjects := filepath.Join(dir, "objects")
	if err := os.MkdirAll(privateObjects, 0700); err != nil {
		return "", err
	}
	env := map[string]string{"GIT_INDEX_FILE": tmp, "GIT_LITERAL_PATHSPECS": "1", "GIT_OBJECT_DIRECTORY": privateObjects, "GIT_ALTERNATE_OBJECT_DIRECTORIES": quoteAlternate(objects)}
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
	unmerged, err := large("ls-files", "-u", "-z")
	if err != nil {
		return "", err
	}
	if len(unmerged) > 0 {
		return "", errors.New("--take cannot use an index with unmerged entries")
	}
	tree, err := run("write-tree")
	if err != nil {
		return "", err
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
			return "", err
		}
		for _, entry := range strings.Split(string(flags), "\x00") {
			if len(entry) > 0 && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
				return "", fmt.Errorf("--take disk selection has an assume-unchanged or skip-worktree entry: %s", entry[2:])
			}
		}
		nested, err := large(append([]string{"ls-files", "--others", "--exclude-standard", "-z", "--"}, disk...)...)
		if err != nil {
			return "", err
		}
		add := []string{"add", "-A", "--"}
		for _, p := range disk {
			add = append(add, ":(literal)"+p)
		}
		for name := range strings.SplitSeq(string(nested), "\x00") {
			// Git lists untracked files one by one, but an untracked nested
			// repository only as its directory.
			if strings.HasSuffix(name, "/") {
				fmt.Fprintf(os.Stderr, "[kwt] --take skipped untracked nested repository %q\n", name)
				add = append(add, ":(exclude,literal)"+strings.TrimSuffix(name, "/"))
			}
		}
		// Exclusion needs pathspec magic, which the literal setting turns off.
		addEnv := maps.Clone(env)
		addEnv["GIT_LITERAL_PATHSPECS"] = "0"
		if _, err := g.RunBytesWithEnvironment(addEnv, add...); err != nil {
			return "", err
		}
		tree, err = run("write-tree")
		if err != nil {
			return "", err
		}
		selectedTree = strings.TrimSpace(string(tree))
	}

	// A patch cannot carry submodules on either side.
	submodules := map[string]bool{}
	for _, rev := range []string{head, selectedTree} {
		listing, err := large("ls-tree", "-r", "-z", rev)
		if err != nil {
			return "", err
		}
		for _, record := range strings.Split(string(listing), "\x00") {
			metadata, name, ok := strings.Cut(record, "\t")
			if !ok {
				continue
			}
			if strings.HasPrefix(metadata, "160000 ") {
				submodules[name] = true
			}
		}
	}
	if len(disk) > 0 && len(submodules) > 0 {
		status, err := large(append([]string{"status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=no", "--ignore-submodules=none", "--"}, disk...)...)
		if err != nil {
			return "", err
		}
		for _, record := range strings.Split(string(status), "\x00") {
			if len(record) >= 4 && submodules[record[3:]] {
				return "", fmt.Errorf("--take cannot carry changes in submodule %q", record[3:])
			}
		}
	}

	for _, p := range paths {
		if p == "." {
			continue
		}
		if _, err := run("rev-parse", "--verify", selectedTree+":"+p); err != nil {
			if _, err := run("rev-parse", "--verify", head+":"+p); err != nil {
				return "", fmt.Errorf("--take path %q absent from source and HEAD", p)
			}
		}
	}
	raw, err := large(append([]string{"diff-tree", "-r", "--raw", "-z", "--no-renames", head, selectedTree, "--"}, paths...)...)
	if err != nil {
		return "", err
	}
	records := strings.Split(string(raw), "\x00")
	for i := 0; i+1 < len(records); i += 2 {
		fields := strings.Fields(records[i])
		if len(fields) >= 2 && (fields[0] == ":160000" || fields[1] == "160000") {
			return "", errors.New("--take cannot carry submodule commit changes")
		}
	}

	// Write directly to the file so binary patches bypass the Git output limit.
	args := []string{"diff-tree", "-r", "--binary", "--full-index", "--no-renames",
		"--output=" + patch, head, selectedTree, "--"}
	_, err = run(append(args, paths...)...)
	return head, err
}

// createWithTakes copies copy_files before applying the selection. Git refuses
// to replace a file that differs from its index, so a clash stops creation
// instead of silently changing what the user picked.
func (m *Manager) createWithTakes(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
	var result shared.CreateResult
	takes, err := parseTakes(opts.Takes)
	if err != nil {
		return result, err
	}
	root, err := m.git.GetRepositoryPath()
	if err != nil {
		return result, err
	}
	dir, err := os.MkdirTemp("", "kwt-take-")
	if err != nil {
		return result, err
	}
	defer os.RemoveAll(dir)
	patch := filepath.Join(dir, "changes.patch")
	protectedNames := credentials.ProtectedNames(m.config)
	head, err := captureTakes(ctx, root, dir, takes, patch, protectedNames)
	if err != nil {
		return result, fmt.Errorf("capture --take: %w", err)
	}
	opts.baseRef, opts.RequireGeneration = head, true
	result, err = m.createGit(ctx, opts)
	if err != nil {
		return result, err
	}
	var setting *models.RepositorySetting
	if !opts.SkipSetup {
		setting = m.copySetupFiles(ctx, result.Path)
	}
	copied := setting != nil && len(setting.CopyFiles) > 0
	if err := applyTakes(ctx, result.Path, patch, head, takes, copied, protectedNames); err != nil {
		err = fmt.Errorf("apply --take: %w", err)
		// A canceled transfer must still clean up the acquired checkout.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, cleanupErr := result.Rollback(cleanup, managed.RollbackFreshOwned); cleanupErr != nil {
			return result, errors.Join(err, fmt.Errorf("remove incomplete worktree %s: %w", result.Path, cleanupErr))
		}
		return shared.CreateResult{}, err
	}
	if setting != nil {
		m.runSetupCommands(ctx, command.NewStandardExecutor(), opts.Branch, result.Path, setting.SetupCommands)
	}
	return result, nil
}

func applyTakes(ctx context.Context, dst, patch, head string, takes []take, copied bool, protectedNames []string) error {
	info, err := os.Stat(patch)
	if err != nil {
		return err
	}
	g := git.NewWithoutCredentials(ctx, dst, protectedNames)
	indexPath, err := g.RunWithContext(ctx, "rev-parse", "--git-path", "index")
	if err != nil {
		return err
	}
	indexPath = strings.TrimSpace(indexPath)
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(dst, indexPath)
	}
	privateIndex := filepath.Join(filepath.Dir(patch), "destination-index")
	if err := copyIndex(indexPath, privateIndex); err != nil {
		return err
	}
	objects, err := g.RunWithContext(ctx, "rev-parse", "--git-path", "objects")
	if err != nil {
		return err
	}
	objects = strings.TrimSpace(objects)
	if !filepath.IsAbs(objects) {
		objects = filepath.Join(dst, objects)
	}
	env := map[string]string{"GIT_INDEX_FILE": privateIndex, "GIT_LITERAL_PATHSPECS": "1", "GIT_OBJECT_DIRECTORY": filepath.Join(filepath.Dir(patch), "objects"), "GIT_ALTERNATE_OBJECT_DIRECTORIES": quoteAlternate(objects)}
	run := func(args ...string) ([]byte, error) { return g.RunBytesWithEnvironment(env, args...) }
	if info.Size() > 0 {
		if _, err := run("apply", "--cached", "--binary", "--whitespace=nowarn", patch); err != nil {
			return err
		}
	}
	tree, err := run("write-tree")
	if err != nil {
		return err
	}
	// Start from the real checkout index so read-tree refuses to overwrite dirty files.
	if err := copyIndex(indexPath, privateIndex); err != nil {
		return err
	}
	// A copy that left a file's content unchanged is not a clash.
	if _, err := run("update-index", "-q", "--refresh"); err != nil {
		return err
	}
	if _, err := run("read-tree", "-m", "-u", head, strings.TrimSpace(string(tree))); err != nil {
		if copied && ctx.Err() == nil {
			return fmt.Errorf("%w\nIf copy_files also writes a file Git names here, copy it or take it, not both", err)
		}
		return err
	}
	if copied {
		// read-tree skips files whose selected version equals HEAD.
		args := []string{"diff-files", "--name-only", "--ignore-submodules=all", "--"}
		for _, sel := range takes {
			args = append(args, cmp.Or(sel.path, "."))
		}
		changed, err := run(args...)
		if err != nil {
			return err
		}
		if len(changed) > 0 {
			return fmt.Errorf("copy_files replaced selected files:\n%s", changed)
		}
	}
	return ctx.Err()
}
