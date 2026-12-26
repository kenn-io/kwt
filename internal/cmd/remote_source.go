package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	repositoryurl "go.kenn.io/kwt/internal/url"
	shared "go.kenn.io/kwt/worktree"
)

var newRemoteSourceRegistry = registry.New

// rejectUnreviewedTake refuses --take in a checkout the user has not reviewed.
// The new branch starts at that checkout's commit, so setup commands, hooks, and
// the layout would run code that its own creation kept from running.
func rejectUnreviewedTake(ctx context.Context, g *git.Git) error {
	path, err := g.GetRepositoryPath()
	if err != nil {
		return err
	}
	generation, err := readPRWorkspaceGeneration(path, path)
	if err != nil && !errors.Is(err, shared.ErrWorktreeGenerationNotFound) {
		return fmt.Errorf("check whether %s was reviewed: %w", path, err)
	}
	imported, err := isImportedPullRequest(ctx, path, generation)
	if err != nil {
		return err
	}
	if imported {
		return fmt.Errorf("--take cannot start from an imported pull request, because setup commands and layouts would run its code: %s", path)
	}
	reg, err := newRemoteSourceRegistry()
	if err != nil {
		return fmt.Errorf("check whether %s was reviewed: %w", path, err)
	}
	// A moved checkout keeps its generation. The record at its old path can stay
	// unreviewed after the checkout was opened at the new one.
	if entry, ok := reg.Get(path); ok && generation != "" && entry.Generation == generation && !entry.UnreviewedRemoteSource {
		return nil
	}
	unreviewed := reg.IsUnreviewedRemoteSource(path) || slices.ContainsFunc(reg.List(), func(entry *registry.WorktreeEntry) bool {
		return entry.UnreviewedRemoteSource && generation != "" && entry.Generation == generation
	})
	if unreviewed {
		return fmt.Errorf("--take would run setup commands and layouts on code you have not reviewed; review %s, run kwt open there, then retry", path)
	}
	return nil
}

// recordOpenedWorktree runs only while the caller holds the worktree identity guard.
func recordOpenedWorktree(ctx context.Context, path, generation string) error {
	reg, entry, replacement, err := openedWorktreeChange(ctx, path, generation)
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

// canOpenWithoutLock reports, without a lock, that path still holds the checkout
// with generation, that no removal of it is running, and that opening it would
// record nothing. Use it only to skip recordOpenedWorktree: the registry record
// lets kwt exec --on and --take trust a checkout, so it may be written only under
// the worktree identity guard.
func canOpenWithoutLock(ctx context.Context, path, generation string) bool {
	gitDir, err := git.NewForInventory(ctx, path, nil).RunWithContext(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return false
	}
	current, err := os.ReadFile(filepath.Join(strings.TrimRight(gitDir, "\r\n"), "kwt-generation"))
	if err != nil || strings.TrimSpace(string(current)) != generation {
		return false
	}
	reg, err := newRemoteSourceRegistry()
	if err != nil || reg.MayBeLocked(path) {
		return false
	}
	_, _, replacement, err := openedWorktreeChange(ctx, path, generation)
	return err == nil && replacement == nil
}

// openedWorktreeChange returns the registry entry for path and what opening the
// checkout must replace it with. The replacement is nil when there is nothing to
// record.
func openedWorktreeChange(
	ctx context.Context, path, generation string,
) (reg *registry.Registry, entry, changed *registry.WorktreeEntry, err error) {
	if generation == "" {
		return nil, nil, nil, nil
	}
	branch, err := exactWorktreeBranch(ctx, path)
	if err != nil || branch == "" {
		return nil, nil, nil, err
	}
	reg, err = newRemoteSourceRegistry()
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
		if info, ok := repositoryurl.CanonicalRepositoryInfoFromRemote(strings.TrimSpace(remote)); remoteErr == nil && ok {
			replacement.Repository = info.FullPath
		}
	}
	if entry != nil && reflect.DeepEqual(*entry, replacement) {
		return reg, entry, nil, nil
	}
	return reg, entry, &replacement, nil
}

// exactWorktreeBranch returns an empty branch for a detached HEAD.
func exactWorktreeBranch(ctx context.Context, path string) (string, error) {
	g := git.NewForInventory(ctx, path, nil)
	ref, err := g.RunWithContext(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	ref = strings.TrimSuffix(strings.TrimSuffix(ref, "\n"), "\r")
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok {
		return "", nil
	}
	return branch, nil
}
