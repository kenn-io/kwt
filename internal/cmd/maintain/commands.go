// Package maintain checks, repairs, and prunes registered projects and worktrees.
package maintain

import "github.com/spf13/cobra"

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{cleanCmd, doctorCmd, projectsCmd, pruneCmd}
}
