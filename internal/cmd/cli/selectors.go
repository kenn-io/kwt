package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ktr0731/go-fuzzyfinder"
	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/finder"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

// MaximumOneSelector accepts at most one worktree name. It rejects an empty one
// because that usually comes from a failed lookup, not from leaving it out.
func MaximumOneSelector(_ *cobra.Command, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("expected at most one worktree, got %q", args)
	}
	if len(args) == 1 && args[0] == "" {
		return errors.New("worktree name or path must not be empty")
	}
	return nil
}

func RejectArguments(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("%s does not accept a path or name, got %q; run it inside that repository", cmd.CommandPath(), args)
}

// WarnUnchecked reports whether pattern can also name a worktree that entries
// do not show, and says where. A path names its worktree in any case.
func WarnUnchecked(entries []*discovery.GlobalWorktreeEntry, pattern string) bool {
	unchecked := discovery.UncheckedRepositories(entries)
	if len(unchecked) == 0 || filepath.IsAbs(pattern) {
		return false
	}
	_, _ = fmt.Fprintf(os.Stderr, "warning: cannot read %s, so %q may also name a worktree there\n",
		strings.Join(unchecked, ", "), pattern)
	return true
}

// ChooseWorktree opens the picker. pattern is empty when the caller named none.
func ChooseWorktree(f *finder.Finder, pattern string, candidates []models.Worktree) (*models.Worktree, error) {
	selected, err := f.SelectWorktree(candidates)
	if err == nil {
		return selected, nil
	}
	var help strings.Builder
	if pattern != "" {
		fmt.Fprintf(&help, "%d worktrees match %q. ", len(candidates), pattern)
	}
	help.WriteString("Pass the path of one of these worktrees:")
	for _, candidate := range candidates {
		fmt.Fprintf(&help, "\n  %s (%s)", candidate.Branch, candidate.Path)
	}
	return nil, PickerError("worktree", err, help.String())
}

// LayoutChooser returns the --select-layout picker.
func LayoutChooser(f *finder.Finder) func([]models.Layout) (models.Layout, error) {
	return func(layouts []models.Layout) (models.Layout, error) {
		selected, err := f.SelectLayout(layouts)
		if err == nil {
			return *selected, nil
		}
		names := make([]string, len(layouts))
		for i, layout := range layouts {
			names[i] = layout.Name
		}
		return models.Layout{}, PickerError("layout", err,
			"Pass --layout instead of --select-layout, with one of: "+strings.Join(names, ", "))
	}
}

// PickerError separates a user's cancel from a picker that could not run, such
// as when there is no terminal. help says how to continue without the picker.
func PickerError(kind string, err error, help string) error {
	if errors.Is(err, fuzzyfinder.ErrAbort) {
		return fmt.Errorf("%s selection cancelled", kind)
	}
	return fmt.Errorf("cannot open the %s picker: %w\n%s", kind, err, help)
}

// OutsideRepository reports whether dir belongs to no Git repository. A
// repository that Git cannot read does not count as outside, and neither does a
// directory whose repository comes from GIT_DIR.
func OutsideRepository(ctx context.Context, g *git.Git, dir string) bool {
	if _, err := g.RunWithContext(ctx, "rev-parse", "--git-dir"); err == nil || ctx.Err() != nil {
		return false
	}
	if _, set := os.LookupEnv("GIT_DIR"); set {
		return false
	}
	present := func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return !errors.Is(err, os.ErrNotExist)
	}
	for {
		// A damaged bare repository can lack HEAD or refs.
		if present(".git") || present("objects") && (present("HEAD") || present("refs")) {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		dir = parent
	}
}

func SelectWorktree(ctx context.Context, cfg *models.Config, pattern string, global bool) (*models.Worktree, error) {
	if global {
		return selectGlobalWorktree(ctx, cfg, pattern)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return selectGlobalWorktree(ctx, cfg, pattern)
	}
	g := git.NewWithContext(ctx, cwd)
	wm := worktree.New(g, cfg)
	var matches []models.Worktree
	if pattern == "" {
		matches, err = wm.ListContext(ctx)
	} else {
		matches, err = wm.FindWorktrees(ctx, pattern)
	}
	if err != nil {
		if OutsideRepository(ctx, g, cwd) {
			return selectGlobalWorktree(ctx, cfg, pattern)
		}
		return nil, err
	}
	if len(matches) == 0 {
		if pattern == "" {
			return nil, fmt.Errorf("no worktrees found")
		}
		return nil, fmt.Errorf("no worktree found matching pattern: %s", pattern)
	}
	if len(matches) == 1 {
		return &matches[0], nil
	}
	return ChooseWorktree(CreateFinder(g, cfg), pattern, matches)
}

func selectGlobalWorktree(ctx context.Context, cfg *models.Config, pattern string) (*models.Worktree, error) {
	entries, err := discovery.DiscoverGlobalWorktreesContext(ctx, cfg.Worktree.BaseDir, cfg.Projects)
	if err != nil {
		return nil, err
	}

	if len(entries) == 0 {
		return nil, fmt.Errorf("no worktrees found across all repositories")
	}

	if pattern != "" {
		WarnUnchecked(entries, pattern)
		entries = discovery.FilterGlobalWorktrees(entries, pattern)
		if len(entries) == 0 {
			return nil, fmt.Errorf("no worktree matches pattern: %s", pattern)
		}
		if len(entries) == 1 {
			selected := entries[0].Model()
			return &selected, nil
		}
	}
	return ChooseWorktree(CreateGlobalFinder(cfg), pattern, discovery.ConvertToWorktreeModels(entries, true))
}

// ResolveWorktreePath finds the directory named by a --worktree flag. It accepts
// any existing absolute path and otherwise selects like kwt get and kwt exec.
func ResolveWorktreePath(ctx context.Context, pattern string, cfg *models.Config) (string, error) {
	if err := MaximumOneSelector(nil, []string{pattern}); err != nil {
		return "", err
	}
	if filepath.IsAbs(pattern) {
		if _, err := os.Stat(pattern); err == nil {
			return pattern, nil
		}
	}
	selected, err := SelectWorktree(ctx, cfg, pattern, false)
	if err != nil {
		return "", err
	}
	return selected.Path, nil
}
