package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
)

func TestRootPersistentPreRunSkipsCwdConfigForBareRoot(t *testing.T) {
	oldMerge := cli.MergeCwdLocal
	defer func() { cli.MergeCwdLocal = oldMerge }()
	called := false
	cli.MergeCwdLocal = func() error {
		called = true
		return nil
	}

	require.NoError(t, rootCmd.PersistentPreRunE(rootCmd, nil))

	assert.False(t, called, "bare root command must not merge cwd local config before launching global TUI")
}

func TestRootPersistentPreRunMergesCwdConfigForSubcommands(t *testing.T) {
	oldMerge := cli.MergeCwdLocal
	defer func() { cli.MergeCwdLocal = oldMerge }()
	called := false
	cli.MergeCwdLocal = func() error {
		called = true
		return nil
	}

	statusCmd, _, err := rootCmd.Find([]string{"status"})
	require.NoError(t, err)
	require.NoError(t, rootCmd.PersistentPreRunE(statusCmd, nil))

	assert.True(t, called, "ordinary subcommands must still merge cwd local config")
}

func TestRootPersistentPreRunReturnsMergeError(t *testing.T) {
	oldMerge := cli.MergeCwdLocal
	defer func() { cli.MergeCwdLocal = oldMerge }()
	cli.MergeCwdLocal = func() error { return errors.New("merge failed") }

	statusCmd, _, err := rootCmd.Find([]string{"status"})
	require.NoError(t, err)
	err = rootCmd.PersistentPreRunE(statusCmd, nil)

	require.Error(t, err)
	assert.EqualError(t, err, "merge failed")
}

func TestRootArgsRejectsUnknownBareArgs(t *testing.T) {
	require.NotNil(t, rootCmd.Args)
	assert.NoError(t, rootCmd.Args(rootCmd, nil))
	assert.Error(t, rootCmd.Args(rootCmd, []string{"unknown"}))
}

func TestRootRunPrintsHelpWhenNotInteractive(t *testing.T) {
	oldStdin, oldStdout, oldRun := cli.StdinIsTerminal, cli.StdoutIsTerminal, runRootTUI
	defer func() {
		cli.StdinIsTerminal = oldStdin
		cli.StdoutIsTerminal = oldStdout
		runRootTUI = oldRun
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	}()
	cli.StdinIsTerminal = func() bool { return false }
	cli.StdoutIsTerminal = func() bool { return false }
	launched := false
	runRootTUI = func(cmd *cobra.Command, args []string) error {
		launched = true
		return nil
	}
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)

	require.NoError(t, runRoot(rootCmd, nil))

	assert.False(t, launched)
	assert.Contains(t, out.String(), "Usage:\n  kwt")
	assert.Contains(t, out.String(), "Available Commands:")
}

func TestRootRunLaunchesTUIWhenInteractive(t *testing.T) {
	oldStdin, oldStdout, oldRun := cli.StdinIsTerminal, cli.StdoutIsTerminal, runRootTUI
	defer func() {
		cli.StdinIsTerminal = oldStdin
		cli.StdoutIsTerminal = oldStdout
		runRootTUI = oldRun
	}()
	cli.StdinIsTerminal = func() bool { return true }
	cli.StdoutIsTerminal = func() bool { return true }
	launched := false
	runRootTUI = func(cmd *cobra.Command, args []string) error {
		launched = true
		return nil
	}

	require.NoError(t, runRoot(rootCmd, nil))

	assert.True(t, launched)
}
