package worktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	gitenv "go.kenn.io/kit/git/env"
	"go.kenn.io/kwt/internal/utils"
)

// hiddenChanges returns the files in the checkout that differ from the index
// but that Git reports as clean, because they are marked skip-worktree or
// assume-unchanged. A marked file that is absent is not a change: a sparse
// checkout marks every file it leaves out.
func (r *Repository) hiddenChanges(ctx context.Context, path string) ([]string, error) {
	out, err := r.run(ctx, path, "ls-files", "-v", "--stage", "-z")
	if err != nil {
		return nil, fmt.Errorf("list files hidden from Git status: %w", err)
	}
	var entries strings.Builder
	for record := range strings.SplitSeq(string(out), "\x00") {
		tag, entry, ok := strings.Cut(record, " ")
		if !ok || tag != "S" && tag == strings.ToUpper(tag) {
			continue
		}
		_, name, _ := strings.Cut(entry, "\t")
		// Git needs the same access to delete a file, so one that cannot be
		// inspected here is not lost.
		if _, err := os.Lstat(filepath.Join(path, filepath.FromSlash(name))); err == nil {
			entries.WriteString(entry)
			entries.WriteByte(0)
		}
	}
	if entries.Len() == 0 {
		return nil, nil
	}

	// Git compares unmarked entries only. Give it an index with just these
	// files, unmarked, so that its own rules for line endings, filters, modes,
	// and symlinks decide what counts as a change.
	dir, err := os.MkdirTemp("", "kwt-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	scratch := *r
	environment := scratch.runner.Env
	if environment == nil {
		environment = os.Environ()
	}
	if scratch.runner.StripEnv {
		// The runner would strip GIT_INDEX_FILE too.
		environment = gitenv.StripAll(environment)
		scratch.runner.StripEnv = false
	}
	scratch.runner = scratch.runner.WithEnv(append(slices.Clone(environment), "GIT_INDEX_FILE="+filepath.Join(dir, "index")))
	// core.ignoreStat would mark the new entries assume-unchanged again. The
	// other settings keep the user's hooks and shared index files out of this.
	args := []string{"-c", "core.ignoreStat=false", "-c", "core.fsmonitor=false", "-c", "core.splitIndex=false", "-c", "core.hooksPath=" + os.DevNull}
	// RunGit cannot pass standard input.
	if _, _, err := scratch.runner.Run(ctx, path, strings.NewReader(entries.String()), append(slices.Clone(args), "update-index", "-z", "--index-info")...); err != nil {
		return nil, fmt.Errorf("compare files hidden from Git status: %w", err)
	}
	out, err = scratch.run(ctx, path, append(args, "ls-files", "--modified", "-z")...)
	if err != nil {
		return nil, fmt.Errorf("compare files hidden from Git status: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), nil
}

// hiddenChangesError puts the file names first because the dashboard cuts long
// lines.
func hiddenChangesError(path string, files []string) *ConditionError {
	quote := func(name string) string {
		if strings.ContainsFunc(name, unicode.IsControl) {
			return strconv.Quote(name)
		}
		return utils.QuoteShellPath(name)
	}
	const limit = 3
	shown := make([]string, 0, limit)
	for _, file := range files[:min(limit, len(files))] {
		shown = append(shown, quote(file))
	}
	names := strings.Join(shown, ", ")
	if extra := len(files) - limit; extra > 0 {
		names += fmt.Sprintf(" and %d more", extra)
	}
	verb := "has"
	if len(files) > 1 {
		verb = "have"
	}
	return &ConditionError{
		Reason: ReasonHiddenChanges, Path: path,
		message: fmt.Sprintf("%s %s changes that Git status hides (skip-worktree or assume-unchanged); see them, one file at a time, with: git -C %s diff %s %s",
			names, verb, quote(path), quote(":"+files[0]), quote(files[0])),
	}
}
