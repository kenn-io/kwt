package inspect

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/utils"
)

var branchesJSON bool

var branchesCmd = &cobra.Command{
	Use:   "branches",
	Short: "List branches available for a new worktree",
	Long: `List local and remote branches that are not already checked out.

Remote candidates use the local branch name a worktree will receive while
retaining the exact remote source ref. Use --json for a stable machine-readable
surface.`,
	Args: cobra.NoArgs,
	RunE: runBranches,
}

func init() {

	branchesCmd.Flags().BoolVar(&branchesJSON, "json", false, "Output in JSON format")
}

func runBranches(cmd *cobra.Command, _ []string) error {
	ctx, err := cli.NewGitCommandContext()
	if err != nil {
		return err
	}
	branches, err := ctx.Git.ListAvailableBranches()
	if err != nil {
		return err
	}
	if branchesJSON {
		// Other callers use a local Source as a branch name. Clients need the
		// full ref because a tag can share that name.
		for i := range branches {
			if !branches[i].IsRemote {
				branches[i].Source = "refs/heads/" + branches[i].Name
			}
		}
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(branches)
	}
	if len(branches) == 0 {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "no available branches")
		return nil
	}
	for _, branch := range branches {
		if branch.IsRemote {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", utils.Printable(branch.Name), utils.Printable(branch.Source))
		} else {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), utils.Printable(branch.Name))
		}
	}
	return nil
}
