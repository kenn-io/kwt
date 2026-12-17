package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	managed "go.kenn.io/kit/git/managed"
	"go.kenn.io/kwt/internal/git"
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
			(p != "" && (path.Clean(p) != p || p == "." || !filepath.IsLocal(p) || (len(p) > 1 && p[1] == ':'))) {
			return nil, fmt.Errorf("invalid --take %q: expected :PATH or .:PATH with a normalized repository-relative path", spec)
		}
		for component := range strings.SplitSeq(p, "/") {
			if strings.EqualFold(component, ".git") {
				return nil, fmt.Errorf("invalid --take %q: cannot select Git metadata", spec)
			}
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

func (m *Manager) checkTakeCopies(takes []take) error {
	if len(m.config.RepositorySettings) == 0 {
		return nil
	}
	root, err := m.git.GetMainRepositoryPath()
	if err != nil {
		return err
	}
	setting := findRepoSetting(m.config.RepositorySettings, root)
	if setting == nil {
		return nil
	}
	for _, pattern := range setting.CopyFiles {
		matches, err := copyFileMatches(root, pattern)
		if err != nil {
			return fmt.Errorf("copy_files: %w", err)
		}
		for _, file := range matches {
			info, err := os.Stat(filepath.Join(root, file))
			if err != nil {
				return err
			}
			if info.IsDir() {
				continue
			}
			for _, sel := range takes {
				if overlaps(file, sel.path) {
					return fmt.Errorf("copy_files match %q conflicts with --take %q", file, sel.path)
				}
			}
		}
	}
	return nil
}

type takeSnapshot struct{ head, index, tree string }

// Capture through a private index. Updating only the disk selections there
// lets one Git patch carry both sources, including binary and mode changes.
func captureTakes(ctx context.Context, root, dir string, takes []take, patch string) (takeSnapshot, error) {
	var snap takeSnapshot
	g := git.NewWithContext(ctx, root)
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
	run := func(args ...string) ([]byte, error) {
		return g.RunBytesWithEnvironment(map[string]string{"GIT_INDEX_FILE": tmp, "GIT_LITERAL_PATHSPECS": "1"}, args...)
	}
	unmerged, err := run("ls-files", "-u", "-z")
	if err != nil {
		return snap, err
	}
	if len(unmerged) > 0 {
		return snap, errors.New("--take cannot use an index with unmerged entries")
	}
	tree, err := run("write-tree")
	if err != nil {
		return snap, err
	}
	snap.index = strings.TrimSpace(string(tree))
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
			if _, err := run("rev-parse", "--verify", snap.index+":"+p); err != nil {
				continue
			}
		}
		disk = append(disk, p)
	}
	snap.tree = snap.index
	if len(disk) > 0 {
		if _, err := run(append([]string{"add", "-A", "--"}, disk...)...); err != nil {
			return snap, err
		}
		tree, err = run("write-tree")
		if err != nil {
			return snap, err
		}
		snap.tree = strings.TrimSpace(string(tree))
	}
	for _, p := range paths {
		if p == "." {
			continue
		}
		if _, err := run("rev-parse", "--verify", snap.tree+":"+p); err != nil {
			if _, err := run("rev-parse", "--verify", snap.head+":"+p); err != nil {
				return snap, fmt.Errorf("--take path %q absent from source and HEAD", p)
			}
		}
	}
	if patch != "" {
		// Write directly to the file so binary patches bypass the Git output limit.
		args := []string{"diff-tree", "-r", "--binary", "--full-index", "--no-renames",
			"--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/",
			"--output=" + patch, snap.head, snap.tree, "--"}
		_, err = run(append(args, paths...)...)
	}
	return snap, err
}

func (m *Manager) createWithTakes(ctx context.Context, opts CreateOptions) (shared.CreateResult, error) {
	var result shared.CreateResult
	takes, err := parseTakes(opts.Takes)
	if err != nil {
		return result, err
	}
	if err = m.checkTakeCopies(takes); err != nil {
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
	before, err := captureTakes(ctx, root, dir, takes, patch)
	if err != nil {
		return result, fmt.Errorf("capture --take: %w", err)
	}
	opts.baseRef, opts.RequireGeneration = before.head, true
	result, err = m.createGit(ctx, opts)
	if err != nil {
		return result, err
	}
	if err = m.applyTakes(ctx, root, result.Path, patch, takes, before); err == nil {
		return result, nil
	}
	// A canceled transfer must still clean up the acquired checkout.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, cleanupErr := result.Rollback(cleanup, managed.RollbackFreshOwned)
	if cleanupErr != nil {
		return result, errors.Join(err, fmt.Errorf("remove incomplete worktree: %w", cleanupErr))
	}
	return shared.CreateResult{}, fmt.Errorf("apply --take: %w", err)
}

func (m *Manager) applyTakes(ctx context.Context, root, dst, patch string, takes []take, before takeSnapshot) error {
	after, err := captureTakes(ctx, root, filepath.Dir(patch), takes, "")
	if err != nil {
		return err
	}
	if before != after {
		return errors.New("--take input changed during creation")
	}
	if err := m.checkTakeCopies(takes); err != nil {
		return err
	}
	info, err := os.Stat(patch)
	if err != nil {
		return err
	}
	if info.Size() > 0 {
		if _, err := git.NewWithContext(ctx, dst).RunWithContext(ctx, "apply", "--binary", "--whitespace=nowarn", patch); err != nil {
			return err
		}
	}
	return ctx.Err()
}
