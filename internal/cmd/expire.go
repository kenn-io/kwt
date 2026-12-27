package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/duration"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/internal/utils"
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
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              runExpire,
	ValidArgsFunction: cli.WorktreeCompletions,
}

func init() {
	rootCmd.AddCommand(expireCmd)
}

func runExpire(cmd *cobra.Command, args []string) error {
	ctx := cli.Context(cmd)
	var lifetime time.Duration
	if args[1] != expireNever {
		var err error
		lifetime, err = duration.Parse(args[1])
		if err != nil {
			return fmt.Errorf("invalid expiration %q: %w; use a duration such as 7d or 12h, or never", args[1], err)
		}
	}
	directory := args[0]
	if !filepath.IsAbs(directory) {
		var err error
		if directory, err = os.Getwd(); err != nil {
			return err
		}
	}
	repo, err := git.NewWithContext(ctx, directory).WorktreeRepository(ctx, nil)
	if err != nil {
		return fmt.Errorf("find the repository of worktree %q: %w", args[0], err)
	}
	// Listing probes checkouts, so it must not hold the repository lock: one
	// stalled folder would block work on every other worktree.
	entries, err := repo.List(ctx, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	if err != nil {
		return err
	}
	selected, err := selectExactWorktree(entries, args[0])
	if err != nil {
		return err
	}
	switch {
	case selected.IsMain:
		return fmt.Errorf("%s is the main worktree, which never expires", selected.Path)
	case selected.Unreadable:
		return fmt.Errorf("cannot read worktree %s: %s", selected.Path, selected.UnreadableReason)
	case !selected.Exists:
		return fmt.Errorf("worktree folder %s is missing; run kwt doctor", selected.Path)
	case selected.Generation == "":
		return fmt.Errorf("worktree %s has no generation; run kwt doctor", selected.Path)
	}
	var expiresAt *time.Time
	if lifetime > 0 {
		at := time.Now().Add(lifetime)
		expiresAt = &at
	}
	if err := changeWorktreeExpiration(ctx, repo, selected, expiresAt); err != nil {
		return err
	}
	if expiresAt == nil {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s does not expire\n", utils.Printable(selected.Path))
	} else {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s expires at %s\n", utils.Printable(selected.Path), expiresAt.Format(time.RFC3339))
	}
	return err
}

// selectExactWorktree finds a worktree by absolute path or full branch name. It
// never guesses, because the choice can lead to deletion.
func selectExactWorktree(entries []shared.Entry, name string) (shared.Entry, error) {
	var matches []shared.Entry
	for _, entry := range entries {
		var match bool
		switch {
		case !filepath.IsAbs(name):
			match = !entry.Detached && entry.Branch == name
		case entry.Unreadable:
			// Resolving an unreadable path could hang.
			match = filepath.Clean(entry.Path) == filepath.Clean(name)
		default:
			match = registry.PathKey(entry.Path) == registry.PathKey(name)
		}
		if match {
			matches = append(matches, entry)
		}
	}
	switch len(matches) {
	case 0:
		return shared.Entry{}, fmt.Errorf("no worktree is exactly %q; pass its full branch name from inside its repository, or its absolute path", name)
	case 1:
		return matches[0], nil
	default:
		return shared.Entry{}, fmt.Errorf("several worktrees have %q checked out; pass an absolute path", name)
	}
}

// changeWorktreeExpiration records expiresAt for the listed worktree, or clears
// the expiration when it is nil. It leaves every other recorded field alone, so
// changing an expiration never counts as reviewing the checkout.
func changeWorktreeExpiration(ctx context.Context, repo *shared.Repository, worktree shared.Entry, expiresAt *time.Time) error {
	reg, err := registry.New()
	if err != nil {
		return fmt.Errorf("failed to open registry: %w", err)
	}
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
			Generation: worktree.Generation, UnreviewedRemoteSource: true,
		}
	case entry.CreationToken != "":
		return fmt.Errorf("worktree creation in progress for %s", worktree.Path)
	case entry.Generation != worktree.Generation:
		return fmt.Errorf("the registry entry for %s belongs to another checkout; run kwt doctor to see the repair, then retry", worktree.Path)
	default:
		replacement = *entry
	}
	replacement.ExpiresAt = expiresAt
	return repo.WithLock(ctx, func(scope *shared.Scope) error {
		// The worktree may have been removed, moved, or replaced since listing.
		if err := scope.ConfirmEntry(ctx, worktree); err != nil {
			return err
		}
		replaced, err := reg.CompareAndSwap(worktree.Path, entry, &replacement)
		if err != nil {
			return err
		}
		if !replaced {
			return fmt.Errorf("the registry entry for %s changed; retry, and run kwt doctor if this repeats", worktree.Path)
		}
		return nil
	})
}
