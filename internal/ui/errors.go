package ui

import (
	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/utils"
)

// PrintErrorsSafely escapes what a command's error prints. Errors quote branch
// names, paths, and text from Git and servers.
func PrintErrorsSafely(command *cobra.Command) {
	wrap := func(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
		if run == nil {
			return nil
		}
		return func(cmd *cobra.Command, args []string) error {
			if err := run(cmd, args); err != nil {
				return &printableError{err}
			}
			return nil
		}
	}
	command.Args = wrap(command.Args)
	command.PersistentPreRunE = wrap(command.PersistentPreRunE)
	command.PreRunE = wrap(command.PreRunE)
	command.RunE = wrap(command.RunE)
	for _, child := range command.Commands() {
		PrintErrorsSafely(child)
	}
}

type printableError struct{ error }

func (e *printableError) Error() string { return utils.PrintableText(e.error.Error()) }
func (e *printableError) Unwrap() error { return e.error }
