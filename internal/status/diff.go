package status

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/service"
)

// DiffResult keeps raw Git output separate so patch consumers get only patch bytes.
type DiffResult struct {
	Base               string
	Tracked, Untracked []string
	Omitted            int
	Output             []byte
}

// Diff compares one verified worktree against a local commit, including edits on disk.
func (s *inspectionService) Diff(
	ctx context.Context, root, from string, paths []string, patch bool,
) (DiffResult, error) {
	if from == "" || strings.HasPrefix(from, "-") || strings.HasPrefix(from, "^") {
		return DiffResult{}, inspectionInvalid("--from requires a local commit")
	}
	paths = slices.Clone(paths)
	for i, path := range paths {
		// Shell completion ends a directory with a slash.
		path = strings.TrimSuffix(path, "/")
		paths[i] = path
		if !filepath.IsLocal(path) || filepath.ToSlash(path) != path || path == "." || filepath.ToSlash(filepath.Clean(path)) != path {
			return DiffResult{}, inspectionInvalid("--path requires a clean repository-relative path")
		}
	}
	var result DiffResult
	_, err := s.inspect(ctx, InspectionRequest{Path: root}, func(ctx context.Context, path string, protected []string) error {
		var err error
		result, err = collectDiff(ctx, path, protected, from, paths, patch)
		return err
	})
	if err != nil {
		if errors.Is(err, errDiffBase) {
			return DiffResult{}, inspectionInvalid("--from did not resolve to a local commit")
		}
		if errors.Is(err, errDiffTooLarge) {
			return DiffResult{}, service.NewError(service.InspectionFailed, errDiffTooLarge.Error(), false, nil, err)
		}
		return DiffResult{}, err
	}
	return result, nil
}

var (
	errDiffBase     = errors.New("cannot resolve diff base")
	errDiffTooLarge = errors.New("the diff is larger than the 1 MiB limit; select fewer files with --path")
)

func collectDiff(
	ctx context.Context, root string, protected []string, from string, paths []string, patch bool,
) (DiffResult, error) {
	repo := git.NewForInventory(ctx, root, protected)
	run := func(args ...string) ([]byte, error) {
		// Avoid index refreshes and lazy fetches; neutralize ambient pathspec
		// modes so --literal-pathspecs works, and keep output locale stable.
		return repo.RunBytesWithEnvironment(map[string]string{
			"GIT_OPTIONAL_LOCKS":  "0",
			"GIT_NO_LAZY_FETCH":   "1",
			"GIT_ALLOW_PROTOCOL":  "",
			"GIT_DIFF_OPTS":       "", // Otherwise it overrides --unified even on the command line.
			"GIT_ICASE_PATHSPECS": "0",
			"GIT_GLOB_PATHSPECS":  "0",
			"LC_ALL":              "C",
		}, args...)
	}
	oid, err := run("rev-parse", "--verify", "-q", from+"^{commit}")
	if err != nil {
		return DiffResult{}, errors.Join(errDiffBase, err)
	}
	result := DiffResult{Base: strings.TrimSpace(string(oid))}
	diff := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color", "--ignore-submodules=none", "--src-prefix=a/", "--dst-prefix=b/"}
	tracked, err := run(append(diff, "--name-only", "-z", result.Base, "--")...)
	if err != nil {
		return DiffResult{}, err
	}
	untracked, err := run("ls-files", "--others", "--exclude-standard", "-z", "--")
	if err != nil {
		return DiffResult{}, err
	}
	// A staged deletion may also appear as an untracked replacement.
	// Count its name once but preserve both labels inside the selection.
	selected := make(map[string]bool)
	filter := func(raw []byte) []string {
		var names []string
		for name := range strings.SplitSeq(string(raw), "\x00") {
			if name == "" {
				continue
			}
			include, seen := selected[name]
			if !seen {
				include = underPaths(name, paths)
				selected[name] = include
				if !include {
					result.Omitted++
				}
			}
			if include {
				names = append(names, name)
			}
		}
		return names
	}
	result.Tracked = filter(tracked)
	result.Untracked = filter(untracked)
	args := append([]string{"--literal-pathspecs"}, diff...)
	if patch {
		args = append(args, "--patch", "--binary", "--unified=3", "--submodule=short")
	} else {
		args = append(args, "--stat=8192,4096", "--stat-graph-width=80")
	}
	args = append(args, result.Base, "--")
	result.Output, err = run(append(args, paths...)...)
	if errors.Is(err, git.ErrStdoutLimitExceeded) {
		err = errors.Join(errDiffTooLarge, err)
	}
	if err != nil {
		return DiffResult{}, err
	}
	return result, nil
}

func underPaths(name string, paths []string) bool {
	for _, path := range paths {
		if name == path || strings.HasPrefix(name, path+"/") {
			return true
		}
	}
	return len(paths) == 0
}
