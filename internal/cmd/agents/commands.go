// Package agents connects coding agents and their terminals to kwt.
package agents

import (
	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/herdrcore"
)

// Commands returns the commands this package adds to the root command.
func Commands() []*cobra.Command {
	return []*cobra.Command{AgentHookCmd, newHerdrCommand(herdrcore.NewClient()), rexCmd}
}
