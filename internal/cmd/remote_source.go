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

	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/pullrequest"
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
	entry, recorded := reg.Get(path)
	if recorded && generation != "" && entry.Generation == generation && !entry.UnreviewedRemoteSource {
		return nil
	}
	unreviewed := reg.IsUnreviewedRemoteSource(path) || slices.ContainsFunc(reg.List(), func(entry *registry.WorktreeEntry) bool {
		return entry.UnreviewedRemoteSource && generation != "" && entry.Generation == generation
	})
	if unreviewed {
		if recorded && entry.Generation != generation {
			return fmt.Errorf("--take would run setup commands and layouts on code you have not reviewed; review %s, run kwt open there, then retry\nkwt has a record of an earlier worktree at this path. If kwt open does not replace it, run kwt doctor to see why", path)
		}
		return fmt.Errorf("--take would run setup commands and layouts on code you have not reviewed; review %s, run kwt open there, then retry", path)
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
	reg, err := newRemoteSourceRegistry()
	if err != nil {
		return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
	}
	entry, _ := reg.Get(path)
	replacement := registry.WorktreeEntry{Path: path, Generation: generation}
	if entry != nil && entry.Generation == generation {
		if branch == "" && !entry.UnreviewedRemoteSource {
			return nil
		}
		replacement = *entry
	}
	// A detached checkout is recorded without a branch, so its review does not
	// let exec --on run on a branch checked out there later.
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
	if entry != nil && entry.Generation != generation {
		gone, err := earlierWorktreeGone(ctx, entry, &replacement)
		if err != nil {
			return fmt.Errorf("workspace opened, but review could not be recorded: %w", err)
		}
		if !gone {
			return nil
		}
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

// earlierWorktreeGone reports whether the worktree that earlier records is gone,
// so that the live one at its path can take the record. A moved worktree keeps
// its generation, and the record can be the only sign that nobody reviewed it.
// It may belong to another clone, so every registered project must be readable.
// The caller holds the worktree identity guard of the live worktree.
func earlierWorktreeGone(ctx context.Context, earlier, live *registry.WorktreeEntry) (bool, error) {
	if earlier.CreationToken != "" || shared.ValidateWorktreeGeneration(earlier.Generation) != nil {
		return false, nil
	}
	if earlier.Repository != "" && !lifecycle.EqualProjectIdentity(earlier.Repository, live.Repository) {
		return false, nil
	}
	imported := false
	err := pullrequest.NewFileStore(prStorePath()).View(ctx, func(records map[string]pullrequest.Provenance) error {
		for _, record := range records {
			workspace := record.Workspace
			imported = imported || samePRPath(workspace.Path, live.Path) ||
				workspace.Generation == live.Generation || workspace.Generation == earlier.Generation
		}
		return nil
	})
	if err != nil || imported {
		return false, err
	}
	snapshot, err := config.LoadGlobalSnapshot()
	if err != nil {
		return false, err
	}
	checkouts := []string{live.Path}
	for _, project := range snapshot.Projects {
		checkouts = append(checkouts, project.Effective.Path)
	}
	for _, checkout := range checkouts {
		// Reading the files directly avoids waiting for another repository's
		// lock while the caller holds this one's.
		commonDir, err := git.NewForInventory(ctx, checkout, nil).GetCommonDir()
		if err != nil {
			return false, ctx.Err()
		}
		gitDirs := []string{commonDir}
		linked, err := os.ReadDir(filepath.Join(commonDir, "worktrees"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		for _, dir := range linked {
			gitDirs = append(gitDirs, filepath.Join(commonDir, "worktrees", dir.Name()))
		}
		for _, gitDir := range gitDirs {
			data, err := os.ReadFile(filepath.Join(gitDir, "kwt-generation"))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			if strings.TrimSpace(string(data)) == earlier.Generation {
				return false, nil
			}
		}
	}
	return true, nil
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
