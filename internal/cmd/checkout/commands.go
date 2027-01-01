// Package checkout adds and removes worktrees.
package checkout

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{addCmd, removeCmd, recoverCmd}
}
