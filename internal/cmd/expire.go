package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/duration"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/url"
	shared "go.kenn.io/kwt/worktree"
)

const expireNever = "never"

var expireCmd = &cobra.Command{
	Use:   "expire <worktree> <duration|never>",
	Short: "Change when a worktree expires",
	Long: `Set, extend, or clear the time after which kwt prune --expired may remove a
worktree. The duration counts from now and takes the same values as
kwt add --expires.

Name the worktree by its exact branch in the current repository or by its
absolute path. Partial matches are refused.`,
	Example: `  # Keep a worktree for another week
  kwt expire feature/experiment 7d

  # Keep a worktree until you remove it
  kwt expire /path/to/worktree never`,
	Args:              cobra.ExactArgs(2),
	PersistentPreRunE: globalOnlyPreRun,
	RunE:              runExpire,
	ValidArgsFunction: getWorktreeCompletions,
}

func init() {
	rootCmd.AddCommand(expireCmd)
}

func runExpire(cmd *cobra.Command, args []string) error {
	ctx := commandContext(cmd)
	var lifetime time.Duration
	if args[1] != expireNever {
		var err error
		lifetime, err = duration.Parse(args[1])
		if err != nil {
			return fmt.Errorf("invalid expiration %q: %w; use a duration such as 7d or 12h, or never", args[1], err)
		}
	}
	repo, selected, err := selectExactWorktree(ctx, args[0])
	if err != nil {
		return err
	}
	if selected.IsMain {
		return fmt.Errorf("%s is the main worktree, which never expires", selected.Path)
	}
	generation, err := repo.EnsureIdentity(ctx, selected.Path, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	if err != nil {
		return err
	}
	reg, err := registry.New()
	if err != nil {
		return fmt.Errorf("failed to open registry: %w", err)
	}
	var expiresAt *time.Time
	if lifetime > 0 {
		at := time.Now().Add(lifetime)
		expiresAt = &at
	}
	err = repo.WithIdentity(ctx, selected.Path, shared.IdentityPolicy{FileName: "kwt-generation", Value: generation}, func(*shared.Scope) error {
		return changeWorktreeExpiration(ctx, reg, selected, generation, expiresAt)
	})
	if err != nil {
		return err
	}
	if expiresAt == nil {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s does not expire\n", selected.Path)
	} else {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s expires at %s\n", selected.Path, expiresAt.Format(time.RFC3339))
	}
	return err
}

// selectExactWorktree finds a worktree by absolute path, or by branch in the
// current repository. It never guesses, because the choice can lead to deletion.
func selectExactWorktree(ctx context.Context, name string) (*shared.Repository, shared.Entry, error) {
	byPath := filepath.IsAbs(name)
	directory := name
	if !byPath {
		current, err := os.Getwd()
		if err != nil {
			return nil, shared.Entry{}, err
		}
		directory = current
	}
	repo, err := git.NewWithContext(ctx, directory).WorktreeRepository(ctx, nil)
	if err != nil {
		return nil, shared.Entry{}, fmt.Errorf("find the repository of worktree %q: %w", name, err)
	}
	inventory, err := repo.Inspect(ctx)
	if err != nil {
		return nil, shared.Entry{}, err
	}
	var matches []shared.Entry
	for _, entry := range inventory.Entries {
		if entry.Bare {
			continue
		}
		if byPath && registry.PathKey(entry.Path) == registry.PathKey(name) ||
			!byPath && name != "" && !entry.Detached && entry.Branch == name {
			matches = append(matches, entry)
		}
	}
	switch len(matches) {
	case 0:
		return nil, shared.Entry{}, fmt.Errorf("no worktree is exactly %q; pass its full branch name from inside its repository, or its absolute path", name)
	case 1:
		return repo, matches[0], nil
	default:
		return nil, shared.Entry{}, fmt.Errorf("several worktrees have %q checked out; pass an absolute path", name)
	}
}

// changeWorktreeExpiration runs while the caller holds the worktree identity
// guard. It leaves every other recorded field alone, so changing an expiration
// never counts as reviewing the checkout.
func changeWorktreeExpiration(ctx context.Context, reg *registry.Registry, worktree shared.Entry, generation string, expiresAt *time.Time) error {
	entry, registered := reg.Get(worktree.Path)
	var replacement registry.WorktreeEntry
	switch {
	case !registered && expiresAt == nil:
		return nil
	case !registered:
		remote, _ := git.NewWithContext(ctx, worktree.Path).GetRepositoryURL()
		repository, _ := url.CanonicalRepositoryIdentityFromRemote(remote)
		replacement = registry.WorktreeEntry{
			Repository: repository, Branch: worktree.Branch, Path: worktree.Path,
			Generation: generation, UnreviewedRemoteSource: true,
		}
	case entry.CreationToken != "":
		return fmt.Errorf("worktree creation in progress for %s", worktree.Path)
	case entry.Generation != generation:
		return fmt.Errorf("the registry entry for %s belongs to another checkout; run kwt doctor to see the repair, then retry", worktree.Path)
	default:
		replacement = *entry
	}
	replacement.ExpiresAt = expiresAt
	replaced, err := reg.CompareAndSwap(worktree.Path, entry, &replacement)
	if err != nil {
		return err
	}
	if !replaced {
		return fmt.Errorf("the registry entry for %s changed; retry, and run kwt doctor if this repeats", worktree.Path)
	}
	return nil
}
