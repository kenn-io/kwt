// Package hub provides the sync commands and publishes worktree metadata to the hub.
package hub

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{syncCmd}
}
