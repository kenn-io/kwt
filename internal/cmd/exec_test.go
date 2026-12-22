package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExecTempSkipsLocalConfig(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	oldMerge, oldConfigErr, oldSkipConfig := mergeCwdLocal, configInitErr, skipConfigInit
	t.Cleanup(func() {
		mergeCwdLocal, configInitErr, skipConfigInit = oldMerge, oldConfigErr, oldSkipConfig
		rootCmd.SetArgs(nil)
	})
	skipConfigInit = false
	mergeErr := errors.New("local config was read")
	mergeCwdLocal = func() error { return mergeErr }

	t.Chdir(newTUITestRepo(t))
	rootCmd.SetArgs([]string{"exec", "--temp", "--rev=missing-ref", "--", "true"})
	err := rootCmd.Execute()
	require.Error(t, err)
	require.NotErrorIs(t, err, mergeErr)
	require.ErrorContains(t, err, "missing-ref")
	rootCmd.SetArgs([]string{"exec", "feature", "--", "true"})
	require.ErrorIs(t, rootCmd.Execute(), mergeErr)
}

func TestExecuteInWorktreeStopsWhenCommandContextIsCanceled(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	err := executeInWorktree(canceled, t.TempDir(), []string{"git", "--version"}, false)

	require.ErrorIs(t, err, context.Canceled)
}
