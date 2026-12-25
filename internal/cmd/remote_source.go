package cmd

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	repositoryurl "go.kenn.io/kwt/internal/url"
	shared "go.kenn.io/kwt/worktree"
)

var newRemoteSourceRegistry = registry.New

// openReviewedWorktree turns the repository's hooks and filters on before the
// workspace starts, since opening a checkout is the user's review, and records
// that review afterward. Callers hold the worktree identity guard.
func openReviewedWorktree(ctx context.Context, path, generation string, protectedNames []string, establish func() error) error {
	if err := git.RestoreReviewedCheckout(ctx, path, protectedNames); err != nil {
		return fmt.Errorf("the worktree is not open yet; retry to open it: %w", err)
	}
	if err := establish(); err != nil {
		return err
	}
	return recordOpenedWorktree(ctx, path, generation)
}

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
	unreviewed := fmt.Errorf("--take would run setup commands and layouts on code you have not reviewed; review %s, run kwt open there, then retry", path)
	// The checkout's own mark decides first. A registry record can be lost when a
	// new worktree reuses the path, and doctor adopts old records as reviewed.
	unopened, err := git.IsUnreviewedCheckout(ctx, path)
	if err != nil {
		return fmt.Errorf("check whether %s was reviewed: %w", path, err)
	}
	if unopened {
		return unreviewed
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
	if reg.IsUnreviewedRemoteSource(path) || slices.ContainsFunc(reg.List(), func(entry *registry.WorktreeEntry) bool {
		return entry.UnreviewedRemoteSource && generation != "" && entry.Generation == generation
	}) {
		return unreviewed
	}
	return nil
}

// recordOpenedWorktree runs only while the caller holds the worktree identity guard.
func recordOpenedWorktree(ctx context.Context, path, generation string) error {
	if generation == "" {
		return nil
	}
	branch, err := exactWorktreeBranch(ctx, path)
	if err != nil {
		return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
	}
	if branch == "" {
		return nil
	}
	reg, err := newRemoteSourceRegistry()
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
		if info, ok := repositoryurl.CanonicalRepositoryInfoFromRemote(strings.TrimSpace(remote)); remoteErr == nil && ok {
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
