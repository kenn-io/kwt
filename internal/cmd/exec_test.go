package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExecTempSkipsLocalConfig(t *testing.T) {
	oldMerge := mergeCwdLocal
	t.Cleanup(func() { mergeCwdLocal = oldMerge })
	mergeErr := errors.New("local config was read")
	mergeCwdLocal = func() error { return mergeErr }

	require.NotNil(t, execCmd.PersistentPreRunE)
	require.NoError(t, execCmd.PersistentPreRunE(execCmd, []string{"--temp", "--", "true"}))
	t.Chdir(newTUITestRepo(t))
	require.NoError(t, runExec(execCmd, []string{"--temp", "--", "git", "--version"}))
	require.ErrorIs(t, runExec(execCmd, []string{"feature", "--", "true"}), mergeErr)
}

func TestExecuteInWorktreeStopsWhenCommandContextIsCanceled(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	err := executeInWorktree(canceled, t.TempDir(), []string{"git", "--version"}, false)

	require.ErrorIs(t, err, context.Canceled)
}
