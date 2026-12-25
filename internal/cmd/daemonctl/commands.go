// Package daemonctl runs and talks to the local kwt daemon.
package daemonctl

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{daemonCmd, serveCmd}
}
