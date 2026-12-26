// Package remote runs commands in worktrees and shells, here or over SSH.
package remote

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{cdCmd, execCmd, execPeerCmd, getCmd, sshCmd}
}
