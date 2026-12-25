package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/status"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/ui"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/internal/worktree"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

var (
	statusWatch     bool
	statusInterval  int
	statusFilter    string
	statusSort      string
	statusJSON      bool
	statusCSV       bool
	statusVerbose   bool
	statusGlobal    bool
	statusStaleDays int
)

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show status of all worktrees",
	Long: `Show status of all worktrees including git status and recent activity.

This command provides a comprehensive view of all worktrees' current state, which is essential
for managing multiple AI coding agents working in parallel across different worktrees.`,
	Example: `  # Table view with basic status
  kwt status
  
  # JSON output for scripting
  kwt status --json
  
  # Watch mode with 5 second interval
  kwt status --watch

  # Show worktrees with uncommitted changes, however old
  kwt status --filter changed
  
  # Global status from anywhere
  kwt status --global`,
	Args: rejectArguments,
	RunE: withGracefulSignals(runStatus),
}

func init() {
	rootCmd.AddCommand(statusCmd)

	statusCmd.Flags().BoolVarP(&statusWatch, "watch", "w", false, "Auto-refresh mode")
	statusCmd.Flags().IntVarP(&statusInterval, "interval", "i", 5, "Refresh interval in seconds for watch mode")
	statusCmd.Flags().StringVarP(&statusFilter, "filter", "f", "", "Filter by status ("+statusFilterNames+")")
	statusCmd.Flags().StringVarP(&statusSort, "sort", "s", "", "Sort by field (branch, modified, activity)")
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "Output as JSON")
	statusCmd.Flags().BoolVar(&statusCSV, "csv", false, "Output as CSV")
	statusCmd.Flags().BoolVarP(&statusVerbose, "verbose", "v", false, "Show additional information")
	statusCmd.Flags().BoolVarP(&statusGlobal, "global", "g", false, "Show all worktrees from base directory")
	statusCmd.Flags().Bool("no-fetch", false, "Has no effect; kept for existing scripts")
	statusCmd.Flags().IntVar(&statusStaleDays, "stale-days", 14, "Days of inactivity before marking as stale")
	statusCmd.MarkFlagsMutuallyExclusive("watch", "json")
	statusCmd.MarkFlagsMutuallyExclusive("watch", "csv")
}

func runStatus(cmd *cobra.Command, args []string) error {
	if err := validateStatusFilter(statusFilter); err != nil {
		return err
	}
	if statusWatch {
		if statusInterval <= 0 {
			return errors.New("--interval must be at least 1 second")
		}
		return runStatusWatch(cmd, time.Duration(statusInterval)*time.Second)
	}

	return runStatusOnce(cmd)
}

func runStatusOnce(cmd *cobra.Command) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	printer := ui.New(&cfg.UI)
	ctx := cmd.Context()

	statuses, err := collectWorktreeStatuses(ctx, cfg, printer)
	if err != nil {
		return fmt.Errorf("failed to collect worktree statuses: %w", err)
	}

	statuses = applyFiltersAndSort(statuses)

	return outputStatuses(statuses, printer, cfg)
}

func runStatusWatch(cmd *cobra.Command, interval time.Duration) error {
	// Load configuration
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	printer := ui.New(&cfg.UI)

	// Setup watch mode (cursor control and cancellation)
	cleanup, ctx := setupWatchMode(cmd.Context())
	defer cleanup()

	// Create refresh function for status updates
	refresh := createRefreshFunction(ctx, cfg, printer)

	// Run the watch loop with periodic refreshes
	return runWatchLoop(ctx, refresh, interval)
}

// setupWatchMode initializes cursor control and cancellation handling
func setupWatchMode(parent context.Context) (func(), context.Context) {
	hideCursor := "\033[?25l"
	showCursor := "\033[?25h"

	fmt.Print(hideCursor)

	ctx, cancel := context.WithCancel(parent)

	cleanup := func() {
		fmt.Print(showCursor)
		cancel()
	}

	return cleanup, ctx
}

// createRefreshFunction creates the refresh function for watch mode
func createRefreshFunction(ctx context.Context, cfg *models.Config, printer *ui.Printer) func() error {
	clearScreen := "\033[H\033[2J"

	return func() error {
		fmt.Print(clearScreen)

		statuses, err := collectWorktreeStatuses(ctx, cfg, printer)
		if err != nil {
			return fmt.Errorf("failed to collect worktree statuses: %w", err)
		}

		statuses = applyFiltersAndSort(statuses)

		// Display summary header
		if err := displayWatchHeader(statuses); err != nil {
			return err
		}

		// Output status details
		if err := outputStatuses(statuses, printer, cfg); err != nil {
			return err
		}

		fmt.Println("\n[Press Ctrl+C to exit]")
		return nil
	}
}

// displayWatchHeader displays the summary header for watch mode
func displayWatchHeader(statuses []*models.WorktreeStatus) error {
	summary := calculateSummary(statuses)
	currentRepo := getCurrentRepository()

	fmt.Printf("Worktrees Status (%s) - Updated: %s\n",
		utils.Printable(currentRepo), time.Now().Format("15:04:05"))
	fmt.Printf("Total: %d | Changed: %d | Staged: %d | Conflicted: %d | Clean: %d | Inactive: %d\n\n",
		summary.Total, summary.Modified, summary.Staged, summary.Conflicted, summary.Clean, summary.Stale)

	return nil
}

// runWatchLoop runs the main watch loop with periodic refreshes
func runWatchLoop(ctx context.Context, refresh func() error, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Initial refresh
	if err := refresh(); err != nil {
		return err
	}

	// Main loop
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := refresh(); err != nil {
				fmt.Printf("Error: %s\n", utils.PrintableText(err.Error()))
			}
		}
	}
}

func collectWorktreeStatuses(ctx context.Context, cfg *models.Config, printer *ui.Printer) ([]*models.WorktreeStatus, error) {
	var worktrees []*models.Worktree

	g, err := git.NewFromCwd()
	if err != nil || statusGlobal {
		globalEntries, err := discovery.DiscoverGlobalWorktreesContext(
			ctx,
			cfg.Worktree.BaseDir,
			cfg.Projects,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to discover worktrees: %w", err)
		}
		for _, entry := range globalEntries {
			model := entry.Model()
			worktrees = append(worktrees, &model)
		}
	} else {
		wm := worktree.New(g, cfg)
		localWorktrees, err := wm.ListContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list worktrees: %w", err)
		}
		// Local worktrees all belong to the repository containing cwd. Enrich
		// them before collection so registered identity precedence and the
		// canonical local fallback match the global status surface.
		enrichStatusWorktreeIdentity(g, cfg.Projects, localWorktrees)
		for i := range localWorktrees {
			worktrees = append(worktrees, &localWorktrees[i])
		}
	}

	collector := status.NewStatusCollectorWithOptions(status.StatusCollectorOptions{
		FetchRemote:    true,
		StaleThreshold: time.Duration(statusStaleDays) * 24 * time.Hour,
		BaseDir:        cfg.Worktree.BaseDir,
		ProtectedNames: credentials.ProtectedNames(cfg),
	})
	collection, err := collector.CollectAll(ctx, worktrees)
	if err != nil {
		return nil, err
	}
	if len(collection.Diagnostics) > 0 {
		diagnostics := make([]error, 0, len(collection.Diagnostics))
		for _, diagnostic := range collection.Diagnostics {
			if shared.IsBacklinkUnreadable(diagnostic.Err) {
				_, _ = fmt.Fprintf(os.Stderr, "warning: status unavailable for %s: %s\n", utils.Printable(diagnostic.Path), utils.PrintableText(diagnostic.Err.Error()))
				continue
			}
			if errors.Is(diagnostic.Err, status.ErrWorktreeMissing) {
				_, _ = fmt.Fprintf(os.Stderr, "warning: worktree folder %s is missing or has no valid .git file; reconnect its drive, or run kwt doctor\n", utils.Printable(diagnostic.Path))
				continue
			}
			diagnostics = append(diagnostics, fmt.Errorf("status unavailable for %s: %w", diagnostic.Path, diagnostic.Err))
		}
		if len(diagnostics) > 0 {
			return nil, errors.Join(diagnostics...)
		}
	}
	return collection.Statuses, nil
}

func enrichStatusWorktreeIdentity(
	g worktree.RepoIdentityGit,
	projects []models.Project,
	worktrees []models.Worktree,
) {
	info, err := worktree.RepositoryInfoWithProjects(g, projects)
	if err != nil {
		return
	}
	for index := range worktrees {
		worktrees[index].Repository = info.FullPath
		worktrees[index].SessionName = tmux.WorkspaceSessionName(
			info,
			worktrees[index].Branch,
			worktrees[index].Path,
		)
	}
}

func applyFiltersAndSort(statuses []*models.WorktreeStatus) []*models.WorktreeStatus {
	if statusFilter != "" {
		statuses = filterStatuses(statuses, statusFilter)
	}

	if statusSort != "" {
		sortStatuses(statuses, statusSort)
	}

	return statuses
}

func outputStatuses(statuses []*models.WorktreeStatus, printer *ui.Printer, cfg *models.Config) error {
	switch {
	case statusJSON:
		return outputJSON(statuses)
	case statusCSV:
		return outputCSV(statuses)
	default:
		return outputTable(statuses, printer, cfg.UI.TildeHome)
	}
}

func getCurrentRepository() string {
	g, err := git.NewFromCwd()
	if err != nil {
		return "all repositories"
	}

	remote, err := g.GetRepositoryURL()
	if err != nil {
		return "local"
	}

	return remote
}

type statusSummary struct {
	Total      int
	Modified   int
	Staged     int
	Conflicted int
	Clean      int
	Stale      int
}

func calculateSummary(statuses []*models.WorktreeStatus) statusSummary {
	summary := statusSummary{Total: len(statuses)}

	for _, s := range statuses {
		switch s.Status {
		case models.WorktreeStatusModified:
			summary.Modified++
		case models.WorktreeStatusStaged:
			summary.Staged++
		case models.WorktreeStatusConflict:
			summary.Conflicted++
		case models.WorktreeStatusClean:
			summary.Clean++
		case models.WorktreeStatusStale:
			summary.Stale++
		}
	}

	return summary
}

// statusFilters maps each filter name to its test. Change filters read the
// counts, because an inactive worktree can still hold uncommitted changes.
var statusFilters = map[string]func(*models.WorktreeStatus) bool{
	"changed":    func(s *models.WorktreeStatus) bool { return countTotalChanges(s.GitStatus) > 0 },
	"modified":   func(s *models.WorktreeStatus) bool { return countTotalChanges(s.GitStatus) > 0 },
	"staged":     func(s *models.WorktreeStatus) bool { return s.GitStatus.Staged > 0 },
	"conflicted": func(s *models.WorktreeStatus) bool { return s.GitStatus.Conflicts > 0 },
	"conflict":   func(s *models.WorktreeStatus) bool { return s.GitStatus.Conflicts > 0 },
	"up to date": func(s *models.WorktreeStatus) bool { return s.Status == models.WorktreeStatusClean },
	"clean":      func(s *models.WorktreeStatus) bool { return s.Status == models.WorktreeStatusClean },
	"inactive":   func(s *models.WorktreeStatus) bool { return s.Status == models.WorktreeStatusStale },
	"stale":      func(s *models.WorktreeStatus) bool { return s.Status == models.WorktreeStatusStale },
}

const statusFilterNames = "changed, staged, conflicted, clean, inactive"

func validateStatusFilter(filter string) error {
	if _, ok := statusFilters[filter]; filter != "" && !ok {
		return fmt.Errorf("unknown status filter %q; use one of: %s", filter, statusFilterNames)
	}
	return nil
}

func filterStatuses(statuses []*models.WorktreeStatus, filter string) []*models.WorktreeStatus {
	matches := statusFilters[filter]
	filtered := make([]*models.WorktreeStatus, 0, len(statuses))
	for _, s := range statuses {
		if matches(s) {
			filtered = append(filtered, s)
		}
	}
	return filtered
}
