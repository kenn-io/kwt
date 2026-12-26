package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func TestExecTempSkipsLocalConfig(t *testing.T) {
	cmdtest.InitConfig(t, t.TempDir())
	oldMerge, oldConfigErr, oldSkipConfig := cli.MergeCwdLocal, cli.ConfigInitErr, skipConfigInit
	t.Cleanup(func() {
		cli.MergeCwdLocal, cli.ConfigInitErr, skipConfigInit = oldMerge, oldConfigErr, oldSkipConfig
		rootCmd.SetArgs(nil)
	})
	skipConfigInit = false
	mergeErr := errors.New("local config was read")
	cli.MergeCwdLocal = func() error { return mergeErr }

	t.Chdir(cmdtest.NewRepo(t))
	rootCmd.SetArgs([]string{"exec", "--temp", "--rev=missing-ref", "--", "true"})
	err := rootCmd.Execute()
	require.Error(t, err)
	require.NotErrorIs(t, err, mergeErr)
	require.ErrorContains(t, err, "missing-ref")
	rootCmd.SetArgs([]string{"exec", "feature", "--", "true"})
	require.ErrorIs(t, rootCmd.Execute(), mergeErr)
}
