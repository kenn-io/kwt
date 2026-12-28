package worktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/url"
)

// RecordOpened records that the user opened the worktree, which is their review
// of its files. The caller holds the worktree identity guard.
func RecordOpened(ctx context.Context, path, generation string) error {
	reg, entry, replacement, err := openedChange(ctx, path, generation)
	if err != nil {
		return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
	}
	if replacement == nil {
		return nil
	}
	replaced, err := reg.CompareAndSwap(path, entry, replacement)
	if err != nil {
		return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
	}
	if !replaced {
		return fmt.Errorf("workspace opened, but review changed concurrently; retry open")
	}
	return nil
}

// CanOpenWithoutLock reports, without a lock, that path still holds the checkout
// with generation, that no removal of it is running, and that opening it would
// change nothing: its hooks and filters are on, and there is nothing to record.
// Use it only to skip a reviewed open: the registry record lets kwt exec --on and
// --take trust a checkout, so it may be written only under the worktree identity
// guard.
func CanOpenWithoutLock(ctx context.Context, path, generation string) bool {
	gitDir, err := git.NewForInventory(ctx, path, nil).RunWithContext(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}
	current, err := os.ReadFile(filepath.Join(strings.TrimRight(gitDir, "\r\n"), "kwt-generation"))
	if err != nil || strings.TrimSpace(string(current)) != generation {
		return false
	}
	reg, err := registry.New()
	if err != nil || reg.MayBeLocked(path) {
		return false
	}
	if unreviewed, err := git.IsUnreviewedCheckout(ctx, path); err != nil || unreviewed {
		return false
	}
	_, _, replacement, err := openedChange(ctx, path, generation)
	return err == nil && replacement == nil
}

// openedChange returns the registry entry for path and what opening the checkout
// must replace it with. The replacement is nil when there is nothing to record.
func openedChange(
	ctx context.Context, path, generation string,
) (reg *registry.Registry, entry, changed *registry.WorktreeEntry, err error) {
	if generation == "" {
		return nil, nil, nil, nil
	}
	branch, err := git.ExactBranch(ctx, path)
	if err != nil || branch == "" {
		return nil, nil, nil, err
	}
	reg, err = registry.New()
	if err != nil {
		return nil, nil, nil, err
	}
	entry, _ = reg.Get(path)
	replacement := registry.WorktreeEntry{Path: path, Generation: generation}
	if entry != nil {
		if entry.Generation != generation {
			return reg, entry, nil, nil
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
		return reg, entry, nil, nil
	}
	return reg, entry, &replacement, nil
}
