// Package inspect reports the state of worktrees without changing them.
package inspect

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{branchesCmd, changesCmd, newDiffCommand(), LandCmd, listCmd, statusCmd}
}
