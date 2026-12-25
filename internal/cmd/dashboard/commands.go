// Package dashboard connects the terminal dashboard to projects, worktrees, and sessions.
package dashboard

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{tuiCmd}
}
