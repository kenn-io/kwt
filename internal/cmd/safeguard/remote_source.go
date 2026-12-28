package safeguard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	shared "go.kenn.io/kwt/worktree"
)

// OpenReviewed turns the repository's hooks and filters on before the
// workspace starts, since opening a checkout is the user's review, and records
// that review afterward. It writes what the user still has to do to warnings.
// Callers hold the worktree identity guard.
func OpenReviewed(ctx context.Context, path, generation string, protectedNames []string, warnings io.Writer, establish func() error) error {
	advice, err := git.RestoreReviewedCheckout(ctx, path, protectedNames)
	if err != nil {
		return fmt.Errorf("the worktree is not open yet; retry to open it: %w", err)
	}
	for _, line := range advice {
		_, _ = fmt.Fprintln(warnings, "warning:", utils.Printable(line))
	}
	if err := establish(); err != nil {
		return err
	}
	return worktree.RecordOpened(ctx, path, generation)
}

// RejectUnreviewedTake refuses --take in a checkout the user has not reviewed.
// The new branch starts at that checkout's commit, so setup commands, hooks, and
// the layout would run code that its own creation kept from running.
func RejectUnreviewedTake(ctx context.Context, g *git.Git) error {
	path, err := g.GetRepositoryPath()
	if err != nil {
		return err
	}
	generation, err := ReadGeneration(path, path)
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
	reg, err := registry.New()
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
