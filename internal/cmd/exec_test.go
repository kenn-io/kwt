package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/pkg/models"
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

	err := executeInWorktree(canceled, &models.Worktree{Path: t.TempDir()}, &execArgs{commandArgs: []string{"git", "--version"}})

	require.ErrorIs(t, err, context.Canceled)
}

func TestExecRelative(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell as both the child and the stay shell")
	}
	base := t.TempDir()
	initCommandTestConfig(t, base)
	oldGlobal, oldStay := execGlobal, execStay
	t.Cleanup(func() { execGlobal, execStay = oldGlobal, oldStay })
	source := newTUITestRepo(t)
	target := filepath.Join(base, "feature")
	runTUITestGit(t, source, "worktree", "add", "-b", "feature", target)
	alias := filepath.Join(base, "alias")
	require.NoError(t, os.Symlink(source, alias))
	sub := filepath.Join("services", "api server")
	require.NoError(t, os.MkdirAll(filepath.Join(source, sub), 0755))
	dest := filepath.Join(target, sub)
	marker := filepath.Join(base, "launched")
	probe := filepath.Join(base, "probe")
	t.Setenv("SHELL", probe)
	t.Setenv("KWT_EXEC_LOG", marker)
	require.NoError(t, os.WriteFile(probe, []byte(`#!/bin/sh
printf '%s:%s\n' "$(pwd -P)" "$1" >> "$KWT_EXEC_LOG"
`), 0700))
	run := func(flags ...string) error {
		return runExec(execCmd, append(flags, "feature", "--", probe, "--relative"))
	}
	check := func(path string) {
		t.Helper()
		physical, err := filepath.EvalSymlinks(path)
		require.NoError(t, err)
		got, err := os.ReadFile(marker)
		require.NoError(t, err)
		require.Equal(t, physical+":--relative\n"+physical+":\n", string(got))
		require.NoError(t, os.Remove(marker))
	}
	t.Chdir(alias)
	require.NoError(t, run("--relative", "--stay"))
	check(target)
	t.Chdir(filepath.Join(alias, sub))
	require.NoError(t, run("--stay"))
	check(target)
	reject := func() {
		t.Helper()
		require.Error(t, run("--relative", "--stay"))
		require.NoFileExists(t, marker)
	}
	reject() // missing directory
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0755))
	require.NoError(t, os.WriteFile(dest, nil, 0600))
	reject()
	require.NoError(t, os.Remove(dest))
	for _, link := range []string{base, target} {
		require.NoError(t, os.Symlink(link, dest))
		reject()
		require.NoError(t, os.Remove(dest))
	}
	require.NoError(t, os.Mkdir(dest, 0755))
	require.NoError(t, run("--stay", "--relative"))
	check(dest)

	// The command can replace its own subdirectory before --stay.
	err := runExec(execCmd, []string{"--relative", "--stay", "feature", "--", "sh", "-c",
		`mv "$1" "$1.old" && ln -s "$2" "$1"`, "sh", dest, base})
	require.ErrorContains(t, err, "outside worktree")
	require.NoFileExists(t, marker)
}

func TestExecRelativeRejectsTemp(t *testing.T) {
	_, err := parseExecArgs(execCmd, []string{"--relative", "--temp", "--", "pwd"})
	require.ErrorContains(t, err, "--temp")
}

func TestExecRelativeChecksRegistration(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	source, other := newTUITestRepo(t), newTUITestRepo(t)
	selectMain := func(path string) *models.Worktree {
		t.Helper()
		t.Chdir(path)
		target, err := selectExecWorktree(t.Context(), &models.Config{}, "", false)
		require.NoError(t, err)
		return target
	}
	foreign := selectMain(other)
	target := selectMain(source)
	_, err := execDirectory(t.Context(), foreign, true)
	require.ErrorContains(t, err, "same repository")
	target.Generation = "00000000000000000000000000000000"
	_, err = execDirectory(t.Context(), target, true)
	require.ErrorContains(t, err, "generation")
}
