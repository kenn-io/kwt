package worktree

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/url"
)

// RecordOpened records that the user opened the worktree, which is their review
// of its files. The caller holds the worktree identity guard.
func RecordOpened(ctx context.Context, path, generation string) error {
	if generation == "" {
		return nil
	}
	branch, err := git.ExactBranch(ctx, path)
	if err != nil {
		return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
	}
	if branch == "" {
		return nil
	}
	reg, err := registry.New()
	if err != nil {
		return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
	}
	entry, _ := reg.Get(path)
	replacement := registry.WorktreeEntry{Path: path, Generation: generation}
	if entry != nil {
		if entry.Generation != generation {
			return nil
		}
		replacement = *entry
	}
	replacement.Branch = branch
	replacement.UnreviewedRemoteSource = false
	if replacement.Repository == "" {
		remote, remoteErr := git.NewForInventory(ctx, path, nil).RunWithContext(ctx, "remote", "get-url", "origin")
		if info, ok := url.CanonicalRepositoryInfoFromRemote(strings.TrimSpace(remote)); remoteErr == nil && ok {
			replacement.Repository = info.FullPath
		}
	}
	if entry != nil && reflect.DeepEqual(*entry, replacement) {
		return nil
	}
	replaced, err := reg.CompareAndSwap(path, entry, &replacement)
	if err != nil {
		return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
	}
	if !replaced {
		return fmt.Errorf("workspace opened, but review changed concurrently; retry open")
	}
	return nil
}
