package checkout

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/hub"
	"go.kenn.io/kwt/internal/config"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/duration"
	"go.kenn.io/kwt/internal/recovery"
	"go.kenn.io/kwt/internal/utils"
)

var (
	recoverTo        string
	recoverDryRun    bool
	recoverJSON      bool
	recoverOlderThan string
	recoverAll       bool
)

var recoverCmd = &cobra.Command{
	Use:   "recover [id]",
	Short: "Recover recently removed worktrees from trash",
	Long: `List, restore, or purge worktrees moved to same-filesystem trash on removal.

Without arguments, purges expired entries and lists recoverable worktrees
(pass --dry-run to inspect without purging expired entries). Pass a trash ID to
restore that worktree intact (including uncommitted edits, ignored files,
submodules, and imported pull-request metadata).`,
	Example: `  # List recoverable worktrees
  kwt recover
  kwt recover list

  # Restore a removed worktree to its original path
  kwt recover 20270101-120000-a1b2c3d4

  # Restore to a different path on the same filesystem
  kwt recover 20270101-120000-a1b2c3d4 --to /path/to/new-dir

  # Permanently delete one trash entry
  kwt recover delete 20270101-120000-a1b2c3d4

  # Purge expired trash entries (or all entries)
  kwt recover prune
  kwt recover prune --older-than 7d
  kwt recover prune --all`,
	Args: cobra.MaximumNArgs(1),
	RunE: runRecover,
}

var recoverListCmd = &cobra.Command{
	Use:   "list",
	Short: "Purge expired entries and list recoverable worktrees in trash",
	Args:  cobra.NoArgs,
	RunE:  runRecoverList,
}

var recoverDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Permanently delete a trash entry",
	Args:  cobra.ExactArgs(1),
	RunE:  runRecoverDelete,
}

var recoverPruneCmd = &cobra.Command{
	Use:   "prune",
	Short: "Permanently delete expired or matching trash entries",
	Args:  cobra.NoArgs,
	RunE:  runRecoverPrune,
}

func init() {
	recoverCmd.Flags().StringVar(&recoverTo, "to", "", "Restore to an alternate path on the same filesystem")
	recoverCmd.Flags().BoolVarP(&recoverDryRun, "dry-run", "d", false, "Preview restoration without modifying disk")
	recoverCmd.Flags().BoolVar(&recoverJSON, "json", false, "Output results as JSON")

	recoverListCmd.Flags().BoolVar(&recoverJSON, "json", false, "Output results as JSON")

	recoverPruneCmd.Flags().StringVar(&recoverOlderThan, "older-than", "", "Delete trash entries older than this duration (e.g. 7d, 24h)")
	recoverPruneCmd.Flags().BoolVar(&recoverAll, "all", false, "Delete all trash entries")
	recoverPruneCmd.Flags().BoolVarP(&recoverDryRun, "dry-run", "d", false, "Preview entries that would be deleted")
	recoverPruneCmd.Flags().BoolVar(&recoverJSON, "json", false, "Output results as JSON")

	recoverCmd.AddCommand(recoverListCmd, recoverDeleteCmd, recoverPruneCmd)
}

func openRecoveryStore() (*recovery.Store, []string, error) {
	home, err := config.CanonicalHome()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve kwt home: %w", err)
	}
	var protectedNames []string
	if snap, err := config.LoadGlobalSnapshotAt(home); err == nil && snap != nil {
		protectedNames = credentials.ProtectedNames(snap.Config)
	}
	return recovery.OpenStore(home), protectedNames, nil
}

func runRecover(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return runRecoverList(cmd, nil)
	}
	store, protectedNames, err := openRecoveryStore()
	if err != nil {
		return err
	}
	ctx := cli.Context(cmd)
	res, err := store.Restore(ctx, args[0], recovery.RestoreOptions{
		TargetPath:     recoverTo,
		DryRun:         recoverDryRun,
		ProtectedNames: protectedNames,
	})
	if err != nil {
		if errors.Is(err, recovery.ErrNotFound) {
			return fmt.Errorf("trash entry %q not found; run `kwt recover --dry-run` to inspect entries without purging expired ones", args[0])
		}
		return err
	}
	if !res.DryRun {
		if cfg, err := hub.LoadConfig(); err == nil {
			hub.PublishForCommand(cmd, cfg)
		}
	}
	if recoverJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	out := cmd.OutOrStdout()
	if res.DryRun {
		_, _ = fmt.Fprintf(out, "Would restore %s to %s", res.ID, utils.Printable(res.Path))
		if res.Detached {
			_, _ = fmt.Fprintf(out, " (detached at %s)", shortRecoverSHA(res.HeadCommit))
		} else if res.Branch != "" {
			_, _ = fmt.Fprintf(out, " (branch %s)", utils.Printable(res.Branch))
		}
		_, _ = fmt.Fprintln(out)
		if res.Note != "" {
			_, _ = fmt.Fprintf(out, "  Note: %s\n", res.Note)
		}
		return nil
	}
	_, _ = fmt.Fprintf(out, "Restored worktree %s to %s\n", res.ID, utils.Printable(res.Path))
	if res.BranchRecreated {
		_, _ = fmt.Fprintf(out, "Recreated branch %s at %s\n", utils.Printable(res.Branch), shortRecoverSHA(res.HeadCommit))
	}
	if res.Note != "" {
		_, _ = fmt.Fprintf(out, "Note: %s\n", res.Note)
	}
	return nil
}

func runRecoverList(cmd *cobra.Command, _ []string) error {
	store, protectedNames, err := openRecoveryStore()
	if err != nil {
		return err
	}
	ctx := cli.Context(cmd)
	if !recoverDryRun {
		store.PruneExpiredBestEffort(ctx, protectedNames)
	}
	manifests, loadFailures, err := store.ListWithErrors()
	if err != nil {
		return err
	}
	for _, lf := range loadFailures {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: unreadable trash entry %s: %v\n", utils.Printable(lf.ID), lf.Err)
	}
	if recoverJSON {
		if manifests == nil {
			manifests = []recovery.Manifest{}
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(manifests)
	}
	out := cmd.OutOrStdout()
	if len(manifests) == 0 {
		_, _ = fmt.Fprintln(out, "No recoverable worktrees in trash.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tREPO\tBRANCH\tEXPIRES\tORIGINAL PATH")
	for _, m := range manifests {
		branch := m.Branch
		if m.Detached || branch == "" {
			branch = "HEAD@" + shortRecoverSHA(m.HeadCommit)
		}
		repo := filepath.Base(m.RepositoryRoot)
		expires := "-"
		if !m.ExpiresAt.IsZero() {
			expires = m.ExpiresAt.Local().Format("2006-01-02")
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			m.ID, utils.Printable(repo), utils.Printable(branch), expires, utils.Printable(m.OriginalPath))
	}
	return w.Flush()
}

func runRecoverDelete(cmd *cobra.Command, args []string) error {
	store, protectedNames, err := openRecoveryStore()
	if err != nil {
		return err
	}
	ctx := cli.Context(cmd)
	if err := store.Delete(ctx, args[0], protectedNames); err != nil {
		if errors.Is(err, recovery.ErrNotFound) {
			return fmt.Errorf("trash entry %q not found", args[0])
		}
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Permanently deleted trash entry %s\n", args[0])
	return nil
}

func runRecoverPrune(cmd *cobra.Command, _ []string) error {
	if recoverAll && strings.TrimSpace(recoverOlderThan) != "" {
		return errors.New("--all and --older-than cannot be used together")
	}
	var olderThan time.Duration
	if strings.TrimSpace(recoverOlderThan) != "" {
		var err error
		olderThan, err = duration.Parse(recoverOlderThan)
		if err != nil {
			return fmt.Errorf("invalid --older-than duration: %w", err)
		}
	}
	store, protectedNames, err := openRecoveryStore()
	if err != nil {
		return err
	}
	ctx := cli.Context(cmd)
	res, pruneErr := store.Prune(ctx, recovery.PruneOptions{
		Now:            time.Now(),
		All:            recoverAll,
		OlderThan:      olderThan,
		ExpiredOnly:    !recoverAll && olderThan == 0,
		DryRun:         recoverDryRun,
		ProtectedNames: protectedNames,
	})
	if recoverJSON {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return pruneErr
	}
	out := cmd.OutOrStdout()
	if recoverDryRun {
		_, _ = fmt.Fprintf(out, "Would delete %d trash entry(s) (%d kept)\n", len(res.Deleted), res.Kept)
		for _, id := range res.Deleted {
			_, _ = fmt.Fprintf(out, "  %s\n", id)
		}
		return pruneErr
	}
	_, _ = fmt.Fprintf(out, "Deleted %d trash entry(s) (%d kept)\n", len(res.Deleted), res.Kept)
	for _, failure := range res.Failed {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "  failed: %s\n", failure)
	}
	return pruneErr
}

func shortRecoverSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	if sha == "" {
		return "unborn"
	}
	return sha
}
