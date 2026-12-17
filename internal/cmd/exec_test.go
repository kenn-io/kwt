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

	t.Chdir(newTUITestRepo(t))
	err := runExec(execCmd, []string{"--temp", "--rev=missing-ref", "--", "true"})
	require.Error(t, err)
	require.NotErrorIs(t, err, mergeErr)
	require.ErrorIs(t, runExec(execCmd, []string{"feature", "--", "true"}), mergeErr)
}

func TestExecuteInWorktreeStopsWhenCommandContextIsCanceled(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	err := executeInWorktree(canceled, t.TempDir(), []string{"git", "--version"}, false)

	require.ErrorIs(t, err, context.Canceled)
}
