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
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/finder"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/tmux"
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

// warnUnchecked reports whether pattern can also name a worktree that entries
// do not show, and says where. A path names its worktree in any case.
func warnUnchecked(entries []*discovery.GlobalWorktreeEntry, pattern string) bool {
	unchecked := discovery.UncheckedRepositories(entries)
	if len(unchecked) == 0 || filepath.IsAbs(pattern) {
		return false
	}
	_, _ = fmt.Fprintf(os.Stderr, "warning: cannot read %s, so %q may also name a worktree there\n",
		strings.Join(unchecked, ", "), pattern)
	return true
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
	help.WriteString("Pass the path of one of these worktrees:")
	for _, candidate := range candidates {
		fmt.Fprintf(&help, "\n  %s (%s)", candidate.Branch, candidate.Path)
	}
	return nil, pickerError("worktree", err, help.String())
}

// layoutChooser returns the --select-layout picker.
func layoutChooser(f *finder.Finder) func([]models.Layout) (models.Layout, error) {
	return func(layouts []models.Layout) (models.Layout, error) {
		selected, err := f.SelectLayout(layouts)
		if err == nil {
			return *selected, nil
		}
		names := make([]string, len(layouts))
		for i, layout := range layouts {
			names[i] = layout.Name
		}
		return models.Layout{}, pickerError("layout", err,
			"Pass --layout instead of --select-layout, with one of: "+strings.Join(names, ", "))
	}
}

// sessionPickerError lists full session names because sessions can share a
// context/identifier label.
func sessionPickerError(err error, sessions []*tmux.Session) error {
	count := make(map[string]int)
	for _, session := range sessions {
		count[session.SessionName]++
	}
	var help strings.Builder
	help.WriteString("Pass the name of one of these sessions, without -i:")
	shared := false
	for _, session := range sessions {
		fmt.Fprintf(&help, "\n  %s (%s)", session.SessionName, formatTmuxSessionLabel(session))
		shared = shared || count[session.SessionName] > 1
	}
	if shared {
		help.WriteString("\nA name listed twice is on both tmux servers and always needs the picker, so run the command in a terminal.")
	}
	return pickerError("session", err, help.String())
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
// repository that Git cannot read does not count as outside, and neither does a
// directory whose repository comes from GIT_DIR.
func outsideRepository(ctx context.Context, g *git.Git, dir string) bool {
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
