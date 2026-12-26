package tmux

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	shared "go.kenn.io/kwt/worktree"
)

// worktreeSession finds the live session marked with the worktree's generation,
// whatever its name is. `git worktree move` keeps the generation but changes the
// path, and so the name and the path marker kwt would look for. A session that
// is already marked with the current path wins over one left at an earlier path.
func worktreeSession(
	ctx context.Context,
	command endpointCommand,
	names []string,
	records map[string]workspaceSessionRecord,
	request WorkspaceEndpointRequest,
) (string, bool, error) {
	if request.WorkspaceGeneration == "" {
		return "", false, nil
	}
	var elsewhere []string
	for _, name := range names {
		if records[name].Generation != request.WorkspaceGeneration || !IsKWTWorktreeSessionName(name) {
			continue
		}
		if records[name].Identity == WorkspacePathIdentity(request.WorkspacePath) {
			return name, true, nil
		}
		elsewhere = append(elsewhere, name)
	}
	for _, name := range elsewhere {
		recorded, err := command.SessionUserOptionContext(ctx, name, workspacePathOption)
		if err != nil {
			return "", false, fmt.Errorf("read workspace path marker: %w", err)
		}
		if worktreeLeft(ctx, trimTmuxField(recorded), request.WorkspacePath, request.WorkspaceGeneration) {
			return name, true, nil
		}
	}
	return "", false, nil
}

// worktreeLeft reports whether the worktree with generation, now at current, is
// no longer at the path its session recorded. A copied folder carries the same
// generation, so while the original is still at recorded, or cannot be read,
// the session belongs to the original.
func worktreeLeft(ctx context.Context, recorded, current, generation string) bool {
	if !filepath.IsAbs(recorded) || recorded == current {
		// Nothing moved: the session's markers are missing or contradict each other.
		return false
	}
	// This read has a time limit, so it comes first: the recorded path can be on
	// a mount that no longer answers.
	gitDir, err := shared.ReadWorktreeBacklink(ctx, recorded)
	if err != nil {
		return false
	}
	recordedInfo, recordedErr := os.Stat(recorded)
	currentInfo, currentErr := os.Stat(current)
	if currentErr != nil {
		return false
	}
	if recordedErr == nil && os.SameFile(recordedInfo, currentInfo) {
		// A link to the new place, or another spelling of the same folder.
		return true
	}
	if gitDir == "" {
		_, err := os.Lstat(filepath.Join(recorded, ".git"))
		return errors.Is(err, fs.ErrNotExist)
	}
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return false
	}
	found, err := os.ReadFile(filepath.Join(gitDir, "kwt-generation"))
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	return err == nil && strings.TrimSpace(string(found)) != generation
}
