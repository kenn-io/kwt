package cmd

import (
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
)

func TestCompletionNeverReadsLocalConfig(t *testing.T) {
	oldMerge, oldQuiet, oldErr := cli.MergeCwdLocal, quietConfigInit, cli.ConfigInitErr
	t.Cleanup(func() { cli.MergeCwdLocal, quietConfigInit, cli.ConfigInitErr = oldMerge, oldQuiet, oldErr })
	cli.ConfigInitErr = nil
	cli.MergeCwdLocal = func() error { return errors.New("local config was read") }

	get, _, err := rootCmd.Find([]string{"get"})
	require.NoError(t, err)
	for _, args := range [][]string{{cobra.ShellCompRequestCmd, "get", ""}, {"completion", "bash"}} {
		quietConfigInit = hidesConfigWarnings(args)
		assert.NoError(t, rootCmd.PersistentPreRunE(get, nil), args)
	}
}
