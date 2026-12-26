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
	"runtime"
	"slices"
	"strings"
	"time"

	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/command"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/filesystem"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/utils"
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
	if err := utils.CopyIndex(src, tmp); err != nil {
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
	if err := os.WriteFile(filepath.Join(dir, capturedChanges), raw, 0600); err != nil {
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

// capturedChanges is the file where captureTakes leaves the raw diff.
const capturedChanges = "changes.raw"

type restrictedFile struct {
	name string
	mode os.FileMode
}

// restrictedFiles returns the captured files that Git would create with more
// access than their source has, with the source's mode. A file that HEAD has
// counts only when Git would let more users read it. Windows has no such modes.
func restrictedFiles(root, dir string) ([]restrictedFile, error) {
	if runtime.GOOS == "windows" {
		return nil, nil
	}
	// A new folder shows which access the user's umask leaves.
	probe := filepath.Join(dir, "umask")
	if err := os.Mkdir(probe, 0777); err != nil {
		return nil, err
	}
	info, err := os.Stat(probe)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, capturedChanges))
	if err != nil {
		return nil, err
	}
	var files []restrictedFile
	records := strings.Split(string(raw), "\x00")
	for i := 0; i+1 < len(records); i += 2 {
		fields, name := strings.Fields(records[i]), records[i+1]
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "100") {
			continue
		}
		source, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err != nil || !source.Mode().IsRegular() {
			// A staged version without a file on disk has no mode to keep.
			continue
		}
		created, mode := info.Mode().Perm(), source.Mode().Perm()
		if fields[1] == "100644" {
			created &^= 0111
			mode &^= 0111
		}
		// A folder can pass on access rules that replace the umask, so check who
		// may read the file without relying on the umask.
		wider := (created | 0444) &^ mode
		if fields[0] != ":000000" {
			wider &= 0444
		}
		if wider != 0 {
			files = append(files, restrictedFile{name: name, mode: mode & created})
		}
	}
	return files, nil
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
	restricted, err := restrictedFiles(root, dir)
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
	if err := applyTakes(ctx, result.Path, patch, head, takes, restricted, copied, protectedNames); err != nil {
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

func applyTakes(ctx context.Context, dst, patch, head string, takes []take, restricted []restrictedFile, copied bool, protectedNames []string) error {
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
	if err := utils.CopyIndex(indexPath, privateIndex); err != nil {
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
	runRestricted := func(args ...string) error {
		for files := range slices.Chunk(restricted, 100) {
			call := append(slices.Clone(args), "--")
			for _, file := range files {
				call = append(call, file.name)
			}
			if _, err := run(call...); err != nil {
				return err
			}
		}
		return nil
	}
	// Git would create these files readable by others, so it leaves them out and
	// placeRestricted writes them afterwards. Git does create .gitattributes files,
	// because it needs their rules to convert the other files.
	var attributes []restrictedFile
	restricted = slices.DeleteFunc(restricted, func(file restrictedFile) bool {
		if path.Base(file.name) != ".gitattributes" {
			return false
		}
		attributes = append(attributes, file)
		return true
	})
	fullIndex := filepath.Join(filepath.Dir(patch), "full-index")
	if len(restricted) > 0 {
		// checkout-index writes every named file, so the index's time does not matter.
		index, err := os.ReadFile(privateIndex)
		if err != nil {
			return err
		}
		if err := os.WriteFile(fullIndex, index, 0600); err != nil {
			return err
		}
		if err := runRestricted("update-index", "--force-remove"); err != nil {
			return err
		}
	}
	tree, err := run("write-tree")
	if err != nil {
		return err
	}
	// Start from the real checkout index so read-tree refuses to overwrite dirty files.
	if err := utils.CopyIndex(indexPath, privateIndex); err != nil {
		return err
	}
	// A copy that left a file's content unchanged is not a clash.
	if _, err := run("update-index", "-q", "--refresh"); err != nil {
		return err
	}
	clash := func(err error) error {
		if copied && ctx.Err() == nil {
			return fmt.Errorf("%w\nIf copy_files also writes a file named here, copy it or take it, not both", err)
		}
		return err
	}
	if _, err := run("read-tree", "-m", "-u", head, strings.TrimSpace(string(tree))); err != nil {
		return clash(err)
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
	if len(attributes) > 0 {
		// After the check above, which takes a changed mode for a replaced file. A
		// root keeps the change inside the worktree if the file became a link.
		root, err := os.OpenRoot(dst)
		if err != nil {
			return err
		}
		defer root.Close()
		for _, file := range attributes {
			// A sparse checkout can leave the file out.
			if err := root.Chmod(filepath.FromSlash(file.name), file.mode); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if len(restricted) > 0 {
		// The checkout now has the selected .gitattributes, so Git converts the
		// contents correctly. The folder around staged is private.
		staged := filepath.Join(filepath.Dir(patch), "restricted")
		env["GIT_INDEX_FILE"] = fullIndex
		if err := runRestricted("checkout-index", "--prefix="+staged+"/"); err != nil {
			return err
		}
		if err := placeRestricted(staged, dst, restricted); err != nil {
			return clash(err)
		}
	}
	return ctx.Err()
}

// placeRestricted copies files from the private folder staged to dst.
func placeRestricted(staged, dst string, files []restrictedFile) error {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, file := range files {
		rel := filepath.FromSlash(file.name)
		if err := copyParents(filesystem.NewStandardFileSystem(), root, filepath.Dir(filepath.Join(staged, rel)), filepath.Dir(rel)); err != nil {
			return err
		}
		if err := placeRestrictedFile(root, filepath.Join(staged, rel), rel, file.mode); err != nil {
			return err
		}
	}
	return nil
}

// placeRestrictedFile creates rel for the user alone and gives it mode only
// through the open file, so nobody can put another file in its place.
func placeRestrictedFile(root *os.Root, src, rel string, mode os.FileMode) error {
	content, err := os.Open(src)
	if err != nil {
		return err
	}
	defer content.Close()
	dst, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("untracked file would be overwritten: %s", filepath.ToSlash(rel))
	}
	if err != nil {
		return err
	}
	_, err = dst.ReadFrom(content)
	return errors.Join(err, dst.Chmod(mode), dst.Close())
}
