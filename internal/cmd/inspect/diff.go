package inspect

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/status"
)

func newDiffCommand() *cobra.Command {
	var from string
	var paths []string
	var patch bool
	cmd := &cobra.Command{
		Use:               "diff <worktree-path> --from <commit> [--path <path>] [--stat | --patch]",
		Short:             "Compare one worktree with a local commit",
		Example:           "  kwt diff /path/to/worktree --from HEAD~2 --path internal/api --stat",
		Args:              cobra.ExactArgs(1),
		PersistentPreRunE: cli.GlobalOnlyPreRun,
		RunE: cli.WithGracefulSignals(func(cmd *cobra.Command, args []string) error {
			if args[0] == "" {
				return fmt.Errorf("worktree path must not be empty")
			}
			root, err := changesPath(args)
			if err != nil {
				return err
			}
			reader := status.NewInspectionService(status.InspectionServiceOptions{
				Inventory: changesCLIInventory{stderr: cmd.ErrOrStderr()},
			})
			result, err := reader.Diff(cli.Context(cmd), root, from, paths, patch)
			if err != nil {
				return err
			}
			metadata := cmd.OutOrStdout()
			if patch {
				metadata = cmd.ErrOrStderr()
			}
			if err := writeDiffSummary(metadata, result); err != nil {
				return err
			}
			if !patch && len(result.Output) > 0 {
				if _, err := io.WriteString(metadata, "\n"); err != nil {
					return err
				}
			}
			_, err = cmd.OutOrStdout().Write(result.Output)
			return err
		}),
	}
	cmd.Flags().StringVar(&from, "from", "", "Local commit to compare against (required)")
	cmd.Flags().StringArrayVar(&paths, "path", nil, "Literal repository-relative file or directory (repeatable)")
	cmd.Flags().Bool("stat", false, "Show tracked change statistics (default)")
	cmd.Flags().BoolVar(&patch, "patch", false, "Write the tracked patch to stdout and summary to stderr")
	cmd.MarkFlagsMutuallyExclusive("stat", "patch")
	return cmd
}

func writeDiffSummary(out io.Writer, result status.DiffResult) error {
	var summary strings.Builder
	fmt.Fprintf(&summary, "Base: %s\nOmitted paths: %d\n", result.Base, result.Omitted)
	for _, name := range result.Tracked {
		fmt.Fprintf(&summary, "Tracked: %q\n", name)
	}
	for _, name := range result.Untracked {
		fmt.Fprintf(&summary, "Untracked: %q\n", name)
	}
	_, err := io.WriteString(out, summary.String())
	return err
}
