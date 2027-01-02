package maintain

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/disk"
	"go.kenn.io/kwt/internal/utils"
)

var (
	diskJSON           bool
	diskGlobal         bool
	diskTop            int
	queryDiskInventory = daemonctl.QueryInventory
)

// WorktreeIgnoredDirs summarizes the largest Git-ignored folders in one worktree.
type WorktreeIgnoredDirs struct {
	WorktreePath string            `json:"worktree_path"`
	Branch       string            `json:"branch"`
	Repository   string            `json:"repository,omitempty"`
	TotalBytes   int64             `json:"total_bytes"`
	IgnoredDirs  []disk.IgnoredDir `json:"ignored_dirs"`
	OmittedCount int               `json:"omitted_count,omitempty"`
	Error        string            `json:"error,omitempty"`
}

// DiskReport is the structured output of `kwt disk --json`.
type DiskReport struct {
	Worktrees  []WorktreeIgnoredDirs `json:"worktrees"`
	TotalBytes int64                 `json:"total_bytes"`
}

var diskCmd = &cobra.Command{
	Use:   "disk",
	Short: "List the largest Git-ignored folders in each worktree (deletes nothing)",
	Long: `List the largest Git-ignored folders and their disk sizes in each worktree so
you can decide what to remove yourself. This command deletes nothing.

Inside a Git repository, lists worktrees for the current repository unless -g
is passed. Outside a Git repository, lists worktrees in the configured base
directory, the same as kwt list.`,
	Example: `  # List top ignored folders in the current repository's worktrees
  kwt disk

  # List across all worktrees in the configured base directory
  kwt disk -g

  # Show all ignored folders per worktree as JSON
  kwt disk --top 0 --json`,
	Args:              cobra.NoArgs,
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              runDisk,
}

func init() {
	diskCmd.Flags().BoolVar(&diskJSON, "json", false, "Output a machine-readable JSON report")
	diskCmd.Flags().BoolVarP(&diskGlobal, "global", "g", false, "Inspect worktrees across the configured base directory")
	diskCmd.Flags().IntVar(&diskTop, "top", 5, "Maximum ignored folders to show per worktree (0 for all)")
}

func runDisk(cmd *cobra.Command, _ []string) error {
	if diskTop < 0 {
		return writeMaintenanceError(cmd, "disk", "invalid_top", fmt.Sprintf("--top must be 0 or greater, got %d", diskTop), 2, diskJSON)
	}

	workingDirectory, err := os.Getwd()
	if err != nil && diskGlobal {
		if err = os.Chdir(string(filepath.Separator)); err == nil {
			workingDirectory, err = os.Getwd()
		}
	}
	if err != nil {
		return writeMaintenanceError(cmd, "disk", "working_directory_failed", err.Error(), 2, diskJSON)
	}
	workingDirectory, err = filepath.Abs(workingDirectory)
	if err != nil {
		return writeMaintenanceError(cmd, "disk", "working_directory_failed", err.Error(), 2, diskJSON)
	}

	ctx := cli.Context(cmd)
	result, err := queryDiskInventory(
		ctx,
		kwt.Request{
			View:             kwt.ViewRepository,
			WorkingDirectory: workingDirectory,
			ForceGlobal:      diskGlobal,
			RequireCurrent:   true,
		},
		config.StdinInteractive(),
		cmd.ErrOrStderr(),
	)
	if err != nil {
		return writeMaintenanceError(cmd, "disk", "inventory_failed", fmt.Sprintf("list worktrees: %v", err), 1, diskJSON)
	}

	report := DiskReport{
		Worktrees: make([]WorktreeIgnoredDirs, 0, len(result.Snapshot.Entries)),
	}
	for _, entry := range result.Snapshot.Entries {
		item := WorktreeIgnoredDirs{
			WorktreePath: entry.Path,
			Branch:       entry.Branch,
			Repository:   entry.Repository.FullPath,
			IgnoredDirs:  []disk.IgnoredDir{},
		}
		if entry.Unreadable {
			item.Error = entry.UnreadableReason
			if item.Error == "" {
				item.Error = "worktree is unreadable"
			}
			report.Worktrees = append(report.Worktrees, item)
			continue
		}
		dirs, total, omitted, listErr := disk.ListIgnoredDirs(ctx, entry.Path, diskTop)
		if listErr != nil {
			item.Error = listErr.Error()
			report.Worktrees = append(report.Worktrees, item)
			continue
		}
		item.IgnoredDirs = dirs
		item.TotalBytes = total
		item.OmittedCount = omitted
		report.TotalBytes += total
		report.Worktrees = append(report.Worktrees, item)
	}

	slices.SortFunc(report.Worktrees, func(a, b WorktreeIgnoredDirs) int {
		if c := cmp.Compare(b.TotalBytes, a.TotalBytes); c != 0 {
			return c
		}
		return cmp.Compare(a.WorktreePath, b.WorktreePath)
	})

	if diskJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	return renderDiskReport(cmd, report)
}

func renderDiskReport(cmd *cobra.Command, report DiskReport) error {
	out := cmd.OutOrStdout()
	if len(report.Worktrees) == 0 {
		_, err := fmt.Fprintln(out, "No worktrees found.")
		return err
	}

	printed := 0
	for _, wt := range report.Worktrees {
		if len(wt.IgnoredDirs) == 0 && wt.Error == "" {
			continue
		}
		if printed > 0 {
			if _, err := fmt.Fprintln(out); err != nil {
				return err
			}
		}
		printed++
		label := utils.Printable(wt.WorktreePath)
		if wt.Branch != "" {
			label = fmt.Sprintf("%s (%s)", label, utils.Printable(wt.Branch))
		}
		if wt.Error != "" {
			if _, err := fmt.Fprintf(out, "%s — error: %s\n", label, utils.PrintableText(wt.Error)); err != nil {
				return err
			}
			continue
		}
		if _, err := fmt.Fprintf(out, "%s — %s\n", label, utils.FormatBytes(wt.TotalBytes)); err != nil {
			return err
		}
		maxPathLen := 0
		for _, d := range wt.IgnoredDirs {
			if n := len(utils.Printable(d.Path)); n > maxPathLen {
				maxPathLen = n
			}
		}
		for _, d := range wt.IgnoredDirs {
			if _, err := fmt.Fprintf(out, "  %-*s  %s\n", maxPathLen, utils.Printable(d.Path), utils.FormatBytes(d.SizeBytes)); err != nil {
				return err
			}
		}
		if wt.OmittedCount > 0 {
			noun := "folders"
			if wt.OmittedCount == 1 {
				noun = "folder"
			}
			if _, err := fmt.Fprintf(out, "  (+%d smaller ignored %s)\n", wt.OmittedCount, noun); err != nil {
				return err
			}
		}
	}

	if printed == 0 {
		_, err := fmt.Fprintln(out, "No ignored folders found.")
		return err
	}
	if report.TotalBytes > 0 {
		if _, err := fmt.Fprintf(out, "\nTotal: %s (nothing deleted)\n", utils.FormatBytes(report.TotalBytes)); err != nil {
			return err
		}
	}
	return nil
}
