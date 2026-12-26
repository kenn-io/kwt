// Package pr lists, imports, and attaches pull-request workspaces.
package pr

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{prCmd}
}
