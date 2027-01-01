package inspect

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/daemonctl"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

var (
	listVerbose        bool
	listJSON           bool
	listGlobal         bool
	listSize           bool
	queryListInventory = daemonctl.QueryInventory
)

// listCmd represents the list command.
var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "Display worktree list",
	Long: `Display a list of worktrees.

When run inside a git repository, shows worktrees for the current repository.
When run outside a git repository, shows all worktrees in the configured base directory.
Use -g flag to always show all worktrees from the base directory.
Use -v flag for detailed information including commit hashes and when each folder last changed.
Use --json flag to output in JSON format for scripting.`,
	Example: `  # Simple list
  kwt list

  # Using the ls alias
  kwt ls

  # Detailed information
  kwt list -v

  # JSON format for scripting
  kwt list --json

  # Show all worktrees from base directory (from anywhere)
  kwt list -g`,
	Args: func(cmd *cobra.Command, args []string) error {
		err := cli.RejectArguments(cmd, args)
		if err == nil || !listJSON {
			return err
		}
		return cli.WriteFailure(cmd, service.Descriptor{
			Code: service.InvalidRequest, Message: err.Error(),
		}, 2, true, "list")
	},
	PersistentPreRunE: cli.GlobalOnlyPreRun,
	RunE:              runList,
}

func init() {

	listCmd.Flags().BoolVarP(&listVerbose, "verbose", "v", false, "Show detailed information")
	listCmd.Flags().BoolVar(&listJSON, "json", false, "Output in JSON format")
	listCmd.Flags().BoolVarP(&listGlobal, "global", "g", false, "Show all worktrees from the configured base directory")
	listCmd.Flags().BoolVar(&listSize, "size", false, "Measure disk size and idle time for each worktree")
}

func runList(cmd *cobra.Command, args []string) error {
	workingDirectory, err := os.Getwd()
	if err != nil && listGlobal {
		// A global list does not depend on the current folder, which can be deleted.
		if err = os.Chdir(string(filepath.Separator)); err == nil {
			workingDirectory, err = os.Getwd()
		}
	}
	if err != nil {
		return writeListFailure(cmd, err, err)
	}
	workingDirectory, err = filepath.Abs(workingDirectory)
	if err != nil {
		return writeListFailure(cmd, err, err)
	}
	result, err := queryListInventory(
		cmd.Context(),
		kwt.Request{
			View: kwt.ViewRepository, WorkingDirectory: workingDirectory,
			ForceGlobal: listGlobal, RequireCurrent: true,
			IncludeProtectedSockets: listJSON,
		},
		config.StdinInteractive(),
		cmd.ErrOrStderr(),
	)
	if err != nil {
		return writeListFailure(cmd, err, fmt.Errorf("failed to list worktrees: %w", err))
	}
	ctx, err := cli.NewCommandContext()
	if err != nil {
		return writeListFailure(cmd, err, err)
	}
	worktrees := make([]models.Worktree, len(result.Snapshot.Entries))
	for index, entry := range result.Snapshot.Entries {
		worktrees[index] = listedWorktree(entry)
	}
	if listSize {
		populateWorktreeUsage(cli.Context(cmd), ctx.Config, worktrees, result.Snapshot.Entries)
	}
	if len(worktrees) == 0 && !listJSON && listGlobal {
		ctx.Printer.PrintInfo("No worktrees found in " + ctx.Config.Worktree.BaseDir)
		return nil
	}
	if listJSON {
		if err := addWorktreeExpirations(worktrees); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "kwt list: expirations are missing: %s\n", utils.PrintableText(err.Error()))
		}
		return ctx.Printer.PrintWorktreesJSON(worktrees)
	}
	ctx.Printer.PrintWorktreesWithSize(worktrees, listVerbose, listSize)
	return nil
}

func populateWorktreeUsage(ctx context.Context, cfg *models.Config, worktrees []models.Worktree, entries []kwt.Entry) {
	procs := lifecycle.SnapshotProcessCWDs(ctx)
	protectedNames := credentials.ProtectedNames(cfg)
	tmuxTmpDir := os.Getenv("TMUX_TMPDIR")
	now := time.Now()
	for i := range worktrees {
		wt := &worktrees[i]
		if wt.Unreadable || wt.Path == "" {
			continue
		}
		hasSession := wt.WorkspaceAddress != "" || (i < len(entries) && entries[i].SessionLive)
		if !hasSession && wt.TmuxAttachMode == models.TmuxAttachProtected && wt.SessionName != "" && wt.TmuxSocketName != "" {
			if state, probeErr := tmux.ProbeProtectedSession(ctx, wt.TmuxSocketName, wt.SessionName, protectedNames, tmuxTmpDir); probeErr == nil && state == tmux.ProtectedSessionLive {
				hasSession = true
			}
		}
		usage, err := lifecycle.MeasureWorktreeUsage(ctx, wt.Path, wt.CreatedAt, hasSession, procs, now)
		if err != nil {
			continue
		}
		size := usage.SizeBytes
		idleSecs := int64(usage.Idle / time.Second)
		active := usage.Active
		wt.SizeBytes = &size
		wt.IdleSeconds = &idleSecs
		wt.Active = &active
	}
}

// addWorktreeExpirations fills in recorded expirations. One recorded for an
// earlier checkout at the same path does not apply to the current one.
func addWorktreeExpirations(worktrees []models.Worktree) error {
	reg, err := registry.New()
	if err != nil {
		return err
	}
	// Match generations before paths: resolving the path of a stalled folder has
	// no timeout, and a lookup by path resolves every registered one.
	// A moved checkout can have a record at each of its paths.
	expiring := make(map[string][]*registry.WorktreeEntry)
	for _, entry := range reg.List() {
		if entry.ExpiresAt != nil && entry.Generation != "" {
			expiring[entry.Generation] = append(expiring[entry.Generation], entry)
		}
	}
	for index := range worktrees {
		worktree := &worktrees[index]
		if worktree.Unreadable {
			continue
		}
		for _, entry := range expiring[worktree.Generation] {
			if registry.PathKey(entry.Path) == registry.PathKey(worktree.Path) {
				worktree.ExpiresAt = entry.ExpiresAt
			}
		}
	}
	return nil
}

func writeListFailure(cmd *cobra.Command, err, humanError error) error {
	if !listJSON {
		return humanError
	}
	return cli.WriteFailure(
		cmd,
		service.AsError(err).Descriptor,
		1,
		true,
		"list",
	)
}

func listedWorktree(entry kwt.Entry) models.Worktree {
	return models.Worktree{
		WorkspaceRuntime: entry.WorkspaceRuntime, WorkspaceAddress: entry.WorkspaceAddress, WorkspaceCreatedMS: entry.WorkspaceCreatedMS, Path: entry.Path, Branch: entry.Branch, CommitHash: entry.CommitHash,
		IsMain: entry.IsMain, CreatedAt: entry.CreatedAt, Generation: entry.Generation,
		Repository: entry.Repository.FullPath, SessionName: entry.SessionName,
		TmuxSocketName: entry.TmuxSocketName, TmuxAttachMode: entry.TmuxAttachMode,
		Unreadable: entry.Unreadable, UnreadableReason: entry.UnreadableReason,
	}
}
