package dashboard

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/status"
	"go.kenn.io/kwt/internal/tmux"
	dashboard "go.kenn.io/kwt/internal/tui"
	"go.kenn.io/kwt/internal/worktree"
)

var tuiCmd = &cobra.Command{
	Use:   "tui",
	Short: "Open the cross-repo worktree dashboard",
	// Isolation: tui must not merge the caller's cwd .kwt.toml. The dashboard
	// is global, and target repo layout defaults are read separately at attach.
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error { return cli.RequireConfig() },
	RunE:              Run,
}

func Run(cmd *cobra.Command, args []string) error {
	if !cli.StdinIsTerminal() || !cli.StdoutIsTerminal() {
		return fmt.Errorf("kwt tui requires an interactive terminal")
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	if cfg.Worktree.BaseDir == "" {
		return fmt.Errorf("worktree.basedir is not configured")
	}
	executable := "tmux"
	if cfg.Workspace.UsesCore() {
		executable = "hc"
	}
	if _, err := exec.LookPath(executable); err != nil {
		return fmt.Errorf("%s not found: %w", executable, err)
	}
	if err := tmux.ValidateLayouts(cfg.Layouts, cfg.Agents); err != nil {
		return err
	}

	backend := newTUIBackend(cfg)
	backend.queryInventory = daemonctl.QueryInventory
	model := newTUIModel(cmd.Context(), backend)
	config.Warnings = backend.notices
	backend.notices.Hold(true)
	final, err := tea.NewProgram(model).Run()
	backend.notices.Hold(false)
	if err != nil {
		return err
	}

	finalModel, ok := final.(dashboard.Model)
	if !ok {
		return nil
	}
	return executeTUIHandoff(cli.Context(cmd), backend, finalModel.Handoff())
}

func newTUIModel(ctx context.Context, backend *tuiBackend) dashboard.Model {
	anchor := launchAnchorPath(backend.launchDir)
	model := dashboard.NewModel(backend, backend.cfg.Worktree.BaseDir).WithInitialAnchor(anchor)
	if anchor == "" {
		return model
	}
	identity := ""
	// The dashboard opens without an initial repository if this one does not respond.
	if err := discovery.ReadRepository(ctx, anchor, func(ctx context.Context) error {
		g := git.NewForInventory(ctx, anchor, backend.protectedNames)
		info, err := worktree.RepositoryInfoWithProjects(g, backend.cfg.Projects)
		if err == nil {
			identity = info.FullPath
		}
		return err
	}); err != nil {
		return model
	}
	return model.WithInitialRepository(anchor, identity)
}

func executeTUIHandoff(ctx context.Context, backend *tuiBackend, handoff dashboard.Handoff) error {
	switch handoff.Kind {
	case dashboard.HandoffAttach:
		if handoff.ExistingOnly {
			return backend.AttachExistingOutsideTmux(ctx, handoff.Row)
		}
		return backend.AttachOutsideTmux(ctx, handoff.Row, handoff.LayoutName)
	case dashboard.HandoffShell:
		path := rowPathForHandoff(handoff.Row)
		if handoff.Row.Workspace == nil {
			if err := status.CheckWorktreeRoot(ctx, path); err != nil {
				if errors.Is(err, status.ErrWorktreeMissing) {
					return fmt.Errorf("cannot use %s: %w; if you moved the folder, run git worktree repair <new-path> in the repository", path, err)
				}
				return fmt.Errorf("cannot use %s: %w", path, err)
			}
		}
		return cli.LaunchShell(ctx, path, backend.protectedNames)
	default:
		return nil
	}
}

// launchAnchorPath resolves symlinks in the launch directory so the initial
// anchor string matches registered workspace paths, which are stored
// symlink-resolved.
func launchAnchorPath(launchDir string) string {
	if launchDir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(launchDir); err == nil {
		return resolved
	}
	return launchDir
}

func rowPathForHandoff(row dashboard.Row) string {
	if row.Workspace != nil {
		return row.Workspace.Path
	}
	if row.Entry != nil {
		return row.Entry.Path
	}
	if row.Status != nil {
		return row.Status.Path
	}
	return ""
}
