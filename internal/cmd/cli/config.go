package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/kwt/internal/config"
)

var (
	// MergeCwdLocal adds the settings of the current checkout's .kwt.toml.
	MergeCwdLocal = config.MergeCwdLocal

	// ConfigInitErr is the root command's failure to initialize configuration.
	ConfigInitErr error
)

// RequireConfig fails when the configuration could not be initialized.
func RequireConfig() error {
	if ConfigInitErr != nil {
		return fmt.Errorf("initialize configuration: %w", ConfigInitErr)
	}
	return nil
}

// GlobalOnlyPreRun replaces the root pre-run for commands that ignore .kwt.toml.
func GlobalOnlyPreRun(*cobra.Command, []string) error {
	return RequireConfig()
}

func HomeDir() string {
	home, _ := os.UserHomeDir()
	return home
}
