package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/finder"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
)

// CommandContext encapsulates common dependencies used across commands.
// This eliminates boilerplate code and provides consistent initialization.
type CommandContext struct {
	Config          *models.Config
	Git             *git.Git
	Printer         *ui.Printer
	WorktreeManager *worktree.Manager
	finder          *finder.Finder // Lazy-loaded
	IsGitRepo       bool
}

// NewCommandContext creates a new command context for commands that don't require git.
func NewCommandContext() (*CommandContext, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	printer := ui.New(&cfg.UI)

	return &CommandContext{
		Config:    cfg,
		Printer:   printer,
		IsGitRepo: false,
	}, nil
}

// NewGitCommandContext creates a new command context for commands that require git repository.
func NewGitCommandContext() (*CommandContext, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	g, err := git.NewFromCwd()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize git: %w", err)
	}

	printer := ui.New(&cfg.UI)
	wm := worktree.New(g, cfg)

	return &CommandContext{
		Config:          cfg,
		Git:             g,
		Printer:         printer,
		WorktreeManager: wm,
		IsGitRepo:       true,
	}, nil
}

// GetFinder returns a finder instance, creating it if needed.
// This provides lazy initialization to avoid creating finders for commands that don't need them.
func (ctx *CommandContext) GetFinder() *finder.Finder {
	if ctx.finder == nil && ctx.Git != nil {
		ctx.finder = finder.NewWithUI(ctx.Git, &ctx.Config.Finder, &ctx.Config.UI)
	}
	return ctx.finder
}

// GetGlobalFinder returns a finder instance for global operations that don't require a git repository.
// This creates a finder with an empty git instance, suitable for global worktree operations.
func (ctx *CommandContext) GetGlobalFinder() *finder.Finder {
	// For global operations, we use an empty git instance
	emptyGit := &git.Git{}
	return finder.NewWithUI(emptyGit, &ctx.Config.Finder, &ctx.Config.UI)
}

// Factory functions for commands that haven't been refactored to use CommandContext yet

// CreateFinder creates a finder instance for local operations with the given git instance.
func CreateFinder(g *git.Git, cfg *models.Config) *finder.Finder {
	return finder.NewWithUI(g, &cfg.Finder, &cfg.UI)
}

// CreateGlobalFinder creates a finder instance for global operations.
func CreateGlobalFinder(cfg *models.Config) *finder.Finder {
	emptyGit := &git.Git{}
	return finder.NewWithUI(emptyGit, &cfg.Finder, &cfg.UI)
}

// DiscoverGlobalWorktrees discovers global worktrees when -g flag is used.
func (ctx *CommandContext) DiscoverGlobalWorktrees() ([]*models.Worktree, error) {
	entries, err := discovery.DiscoverGlobalWorktrees(ctx.Config.Worktree.BaseDir, ctx.Config.Projects)
	if err != nil {
		return nil, err
	}

	worktrees := make([]*models.Worktree, 0, len(entries))
	for _, entry := range entries {
		model := entry.Model()
		worktrees = append(worktrees, &model)
	}

	return worktrees, nil
}

// GetWorktrees returns worktrees with support for both global and local modes
func (ctx *CommandContext) GetWorktrees(forceGlobal bool) ([]*models.Worktree, error) {
	// Use global discovery if forced or not in a git repository
	if forceGlobal || !ctx.IsGitRepo {
		return ctx.DiscoverGlobalWorktrees()
	}

	// Use local worktree manager for repository-specific worktrees
	localWorktrees, err := ctx.WorktreeManager.List()
	if err != nil {
		return nil, fmt.Errorf("failed to list worktrees: %w", err)
	}

	// Convert []models.Worktree to []*models.Worktree
	var worktrees []*models.Worktree
	for i := range localWorktrees {
		worktrees = append(worktrees, &localWorktrees[i])
	}

	return worktrees, nil
}

// WithGlobalLocalSupport handles commands that support both global and local modes.
// Outside a repository it uses the global mode.
func (ctx *CommandContext) WithGlobalLocalSupport(
	commandContext context.Context,
	forceGlobal bool,
	localFn func(*CommandContext) error,
	globalFn func(*CommandContext) error,
) error {
	if forceGlobal || !ctx.IsGitRepo {
		return globalFn(ctx)
	}
	if cwd, err := os.Getwd(); err != nil || outsideRepository(commandContext, ctx.Git, cwd) {
		return globalFn(ctx)
	}
	return localFn(ctx)
}

// ExecuteWithContext creates a command context and executes the provided function.
// This is the main wrapper function that eliminates boilerplate in command implementations.
func ExecuteWithContext(requiresGit bool, fn func(*CommandContext) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		var ctx *CommandContext
		var err error

		if requiresGit {
			ctx, err = NewGitCommandContext()
		} else {
			ctx, err = NewCommandContext()
		}

		if err != nil {
			return err
		}

		return fn(ctx)
	}
}

// ExecuteWithArgs is a variant that passes command arguments to the function.
func ExecuteWithArgs(requiresGit bool, fn func(*CommandContext, *cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		var ctx *CommandContext
		var err error

		if requiresGit {
			ctx, err = NewGitCommandContext()
		} else {
			ctx, err = NewCommandContext()
		}

		if err != nil {
			return err
		}

		return fn(ctx, cmd, args)
	}
}
