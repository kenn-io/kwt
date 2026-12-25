package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/fslink"
	gitcmd "go.kenn.io/kit/git/cmd"
)

// operationInProgress names the Git operation that waits in the worktree with
// this administrative directory, or returns "". A rebase comes first because it
// can also leave the files of a cherry-pick or merge.
func (r *Repository) operationInProgress(ctx context.Context, gitDir string) (string, error) {
	for _, operation := range []struct{ file, name string }{
		{"rebase-merge", "rebase"},
		{"rebase-apply/applying", "git am"},
		{"rebase-apply", "rebase"},
		{"MERGE_HEAD", "merge"},
		{"CHERRY_PICK_HEAD", "cherry-pick"},
		{"REVERT_HEAD", "revert"},
		// Commits remain after the user committed the one that stopped.
		{"sequencer/todo", "cherry-pick or revert"},
		{"BISECT_LOG", "bisect"},
	} {
		_, err := os.Lstat(filepath.Join(gitDir, filepath.FromSlash(operation.file)))
		if err == nil {
			return operation.name, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("check for a Git operation in progress: %w", err)
		}
	}
	// The reftable format keeps these two in its tables, where only Git finds them.
	if _, err := os.Lstat(filepath.Join(gitDir, "reftable")); err != nil {
		return "", nil
	}
	for ref, name := range map[string]string{"CHERRY_PICK_HEAD": "cherry-pick", "REVERT_HEAD": "revert"} {
		_, err := r.run(ctx, r.path, "--git-dir="+gitDir, "rev-parse", "--verify", "--quiet", ref)
		if err == nil {
			return name, nil
		}
		if !gitcmd.IsExitCode(err, 1) {
			return "", fmt.Errorf("check for a Git operation in progress: %w", err)
		}
	}
	return "", nil
}

func operationError(path, operation string) *ConditionError {
	return &ConditionError{
		Reason: ReasonOperationInProgress, Path: path,
		message: fmt.Sprintf("%s in progress in %s; finish or abort it, or delete the worktree anyway with kwt remove --force", operation, path),
	}
}

// branchInOperation reports whether a stopped rebase or bisect in any worktree
// will return to the branch or move it. Git lists such a worktree as detached,
// but its own branch command refuses to move the branch.
func (r *Repository) branchInOperation(branch string) (bool, error) {
	worktrees := filepath.Join(r.commonDir, "worktrees")
	entries, err := os.ReadDir(worktrees)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	gitDirs := []string{r.commonDir}
	for _, entry := range entries {
		if entry.IsDir() {
			gitDirs = append(gitDirs, filepath.Join(worktrees, entry.Name()))
		}
	}
	for _, gitDir := range gitDirs {
		for _, file := range []string{"rebase-merge/head-name", "rebase-merge/update-refs", "rebase-apply/head-name", "BISECT_START"} {
			data, err := fslink.ReadFile(filepath.Join(gitDir, filepath.FromSlash(file)))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return false, err
			}
			for line := range strings.Lines(string(data)) {
				// BISECT_START has the short name.
				if strings.TrimPrefix(strings.TrimSpace(line), "refs/heads/") == branch {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
