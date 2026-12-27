package remote

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/config"
)

var (
	getGlobal        bool
	getNullTerminate bool
)

var getCmd = &cobra.Command{
	Use:   "get [pattern]",
	Short: "Get worktree path",
	Long: `Get worktree path matching the pattern.

Outside a repository, all projects are searched.
If multiple worktrees match the pattern, an interactive fuzzy finder will be shown.
If no pattern is provided, all worktrees will be shown in the fuzzy finder.

The path is printed to stdout, making it suitable for shell command substitution:
  cd $(kwt get feature)`,
	Example: `  # Get path and change directory
  cd $(kwt get feature)
  
  # Use with other commands
  ls -la $(kwt get main)
  
  # Use null-terminated output with xargs
  kwt get -0 feature | xargs -0 -I {} echo "Path: {}"
  
  # Get global worktree path
  kwt get -g project:feature`,
	Args: cli.MaximumOneSelector,
	RunE: runGet,
	ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return cli.WorktreeCompletions(cmd, args, toComplete)
	},
}

func init() {

	getCmd.Flags().BoolVarP(&getGlobal, "global", "g", false, "Get from all repositories")
	getCmd.Flags().BoolVarP(&getNullTerminate, "null", "0", false, "Output null-terminated path")
}

func runGet(cmd *cobra.Command, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	var pattern string
	if len(args) > 0 {
		pattern = args[0]
	}
	selected, err := cli.SelectWorktree(cli.Context(cmd), cfg, pattern, getGlobal)
	if err != nil {
		return err
	}
	if err := requireWorktreeFolder(cli.Context(cmd), selected); err != nil {
		return err
	}

	// Output the path
	if getNullTerminate {
		_, _ = fmt.Fprintf(os.Stdout, "%s\x00", selected.Path)
	} else {
		_, _ = fmt.Fprintln(os.Stdout, selected.Path)
	}

	return nil
}
