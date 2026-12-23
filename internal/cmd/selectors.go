package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ktr0731/go-fuzzyfinder"
	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/finder"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
)

// maximumOneSelector accepts at most one worktree name. It rejects an empty one
// because that usually comes from a failed lookup, not from leaving it out.
func maximumOneSelector(_ *cobra.Command, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("expected at most one worktree, got %q", args)
	}
	if len(args) == 1 && args[0] == "" {
		return errors.New("worktree name or path must not be empty")
	}
	return nil
}

func rejectArguments(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("%s does not accept a path or name, got %q; run it inside that repository", cmd.CommandPath(), args)
}

// chooseWorktree opens the picker. pattern is empty when the caller named none.
func chooseWorktree(f *finder.Finder, pattern string, candidates []models.Worktree) (*models.Worktree, error) {
	selected, err := f.SelectWorktree(candidates)
	if err == nil {
		return selected, nil
	}
	var help strings.Builder
	if pattern != "" {
		fmt.Fprintf(&help, "%d worktrees match %q. ", len(candidates), pattern)
	}
	help.WriteString("Pass one of these names or paths:")
	for _, candidate := range candidates {
		fmt.Fprintf(&help, "\n  %s (%s)", candidate.Branch, candidate.Path)
	}
	return nil, pickerError("worktree", err, help.String())
}

// pickerError separates a user's cancel from a picker that could not run, such
// as when there is no terminal. help says how to continue without the picker.
func pickerError(kind string, err error, help string) error {
	if errors.Is(err, fuzzyfinder.ErrAbort) {
		return fmt.Errorf("%s selection cancelled", kind)
	}
	return fmt.Errorf("cannot open the %s picker: %w\n%s", kind, err, help)
}

// outsideRepository reports whether dir belongs to no Git repository. A
// repository that Git cannot read does not count as outside.
func outsideRepository(ctx context.Context, g *git.Git, dir string) bool {
	if _, err := g.RunWithContext(ctx, "rev-parse", "--git-dir"); err == nil || ctx.Err() != nil {
		return false
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		dir = parent
	}
}
