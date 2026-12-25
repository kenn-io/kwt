// Package sessions opens, lists, attaches to, stops, and restores terminal sessions.
package sessions

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{openCmd, sessionCmd, tmuxCmd, workspaceCmd}
}
