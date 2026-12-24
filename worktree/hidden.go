package worktree

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	gitenv "go.kenn.io/kit/git/env"
	"go.kenn.io/kwt/internal/utils"
)

// ErrHiddenChangesUnknown reports that Git could not compare the files that its
// status hides, so removing the worktree might lose edits.
var ErrHiddenChangesUnknown = errors.New("cannot check for changes hidden from Git status")

// hiddenChanges returns the files in the checkout that differ from the index
// but that Git reports as clean, because they are marked skip-worktree or
// assume-unchanged. A marked file that is absent is not a change: a sparse
// checkout marks every file it leaves out. gitDir is the worktree's own
// administrative directory.
func (r *Repository) hiddenChanges(ctx context.Context, path, gitDir string) ([]string, error) {
	// An empty core.fsmonitor turns the monitor off in every Git version. The
	// built-in one would leave a daemon watching the folder being deleted.
	// core.ignoreStat would mark files again, and the other two settings keep
	// shared index files and the user's hooks out of this.
	settings := []string{"-c", "core.fsmonitor=", "-c", "core.ignoreStat=false", "-c", "core.splitIndex=false", "-c", "core.hooksPath=" + os.DevNull}
	out, err := r.run(ctx, path, slices.Concat(settings, []string{"ls-files", "-v", "--stage", "-z"})...)
	if err != nil {
		return nil, err
	}
	marked := make(map[string]bool)
	var skipWorktree, assumeUnchanged strings.Builder
	var changed []string
	for record := range strings.SplitSeq(string(out), "\x00") {
		entry, name, ok := strings.Cut(record, "\t")
		if !ok || entry[0] != 'S' && !unicode.IsLower(rune(entry[0])) {
			continue
		}
		file := filepath.Join(path, filepath.FromSlash(name))
		// Git needs the same access to delete a file, so one that cannot be
		// inspected here is not lost.
		if _, err := os.Lstat(file); err != nil {
			continue
		}
		if strings.HasPrefix(entry[2:], "160000 ") {
			dirty, err := r.submoduleDirty(ctx, file, settings)
			if err != nil {
				return nil, err
			}
			if dirty {
				changed = append(changed, name)
				continue
			}
		}
		marked[name] = true
		if entry[0] == 'S' || entry[0] == 's' {
			skipWorktree.WriteString(name + "\x00")
		}
		if entry[0] != 'S' {
			assumeUnchanged.WriteString(name + "\x00")
		}
	}
	if len(marked) == 0 {
		return changed, nil
	}

	// Git compares unmarked files only, so unmark these in a copy of the index.
	// The copy keeps what a new index would lack: file times, so that unchanged
	// files are not read or filtered again, and attribute files that a sparse
	// checkout leaves out.
	dir, err := os.MkdirTemp("", "kwt-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	index := filepath.Join(dir, "index")
	if err := utils.CopyIndex(filepath.Join(gitDir, "index"), index); err != nil {
		return nil, err
	}
	private := *r
	environment := private.runner.Env
	if environment == nil {
		environment = os.Environ()
	}
	if private.runner.StripEnv {
		// The runner would strip GIT_INDEX_FILE too.
		environment = gitenv.StripAll(environment)
		private.runner.StripEnv = false
	}
	private.runner = private.runner.WithEnv(append(slices.Clone(environment), "GIT_INDEX_FILE="+index))
	// Git clears only one kind of mark per call.
	for _, pass := range []struct{ option, names string }{
		{"--no-skip-worktree", skipWorktree.String()},
		{"--no-assume-unchanged", assumeUnchanged.String()},
	} {
		if pass.names == "" {
			continue
		}
		// RunGit cannot pass standard input.
		args := slices.Concat(settings, []string{"update-index", pass.option, "-z", "--stdin"})
		if _, _, err := private.runner.Run(ctx, path, strings.NewReader(pass.names), args...); err != nil {
			return nil, err
		}
	}
	args := slices.Concat(settings, []string{"--literal-pathspecs", "ls-files", "--modified", "-z", "--"})
	// Naming the files keeps Git from comparing and filtering all others. That
	// is only possible while they fit on a command line.
	if skipWorktree.Len()+assumeUnchanged.Len() < 16<<10 {
		args = slices.AppendSeq(args, maps.Keys(marked))
	}
	out, err = private.run(ctx, path, args...)
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(string(out), "\x00") {
		if marked[name] {
			changed = append(changed, name)
		}
	}
	return changed, nil
}

// submoduleDirty reports whether a checked-out submodule has changes inside.
// Comparing it with the index finds only a different commit.
func (r *Repository) submoduleDirty(ctx context.Context, path string, settings []string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil {
		return false, nil
	}
	// Without optional locks, status leaves the submodule's own index alone.
	out, err := r.run(ctx, path, slices.Concat(settings, []string{"--no-optional-locks", "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none"})...)
	return len(out) > 0, err
}

// hiddenChangesError puts the file names first because the dashboard cuts long
// lines.
func hiddenChangesError(path string, files []string) *ConditionError {
	printable := func(name string) bool {
		return utf8.ValidString(name) && !strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
	}
	const limit = 3
	shown := make([]string, 0, limit)
	for _, file := range files[:min(limit, len(files))] {
		if printable(file) {
			shown = append(shown, utils.QuoteShellPath(file))
		} else {
			shown = append(shown, strconv.Quote(file))
		}
	}
	message := strings.Join(shown, ", ")
	if extra := len(files) - limit; extra > 0 {
		message += fmt.Sprintf(" and %d more", extra)
	}
	verb := "has"
	if len(files) > 1 {
		verb = "have"
	}
	message += " " + verb + " changes that Git status hides (skip-worktree or assume-unchanged)"
	// Escaped names are not safe to paste into a shell, and a contributor may
	// have chosen them, so print no command for those.
	file := files[0]
	if target := filepath.Join(path, filepath.FromSlash(file)); printable(target) {
		command := fmt.Sprintf("git -C %s diff %s -- %s", utils.QuoteShellPath(path), utils.QuoteShellPath(":"+file), utils.QuoteShellPath(file))
		if info, err := os.Lstat(target); err == nil && info.IsDir() {
			command = fmt.Sprintf("git -C %s status", utils.QuoteShellPath(target))
		}
		message += "; see them, one at a time, with: " + command
	}
	return &ConditionError{Reason: ReasonHiddenChanges, Path: path, message: message}
}
