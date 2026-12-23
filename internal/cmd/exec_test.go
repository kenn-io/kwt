package cmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gofrs/flock"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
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

	err := executeInWorktree(canceled, &models.Worktree{Path: t.TempDir()}, &execArgs{commandArgs: []string{"git", "--version"}}, nil)

	require.ErrorIs(t, err, context.Canceled)
}

func TestSelectExecWorktreeSearchesAllProjectsOnlyOutsideRepository(t *testing.T) {
	base := newShortTUITestRoot(t)
	initCommandTestConfig(t, base)
	cfg := &models.Config{Worktree: models.WorktreeConfig{BaseDir: base}}
	runTUITestGit(t, newTUITestRepo(t), "worktree", "add", "-b", "outer", filepath.Join(base, "outer"))
	t.Chdir(t.TempDir())

	selected, err := selectExecWorktree(t.Context(), cfg, "outer", false)
	require.NoError(t, err)
	require.Equal(t, "outer", selected.Branch)

	// A repository Git cannot read must not send the command to another project.
	require.NoError(t, os.WriteFile(".git", []byte("gitdir: /missing\n"), 0600))
	_, err = selectExecWorktree(t.Context(), cfg, "outer", false)
	require.Error(t, err)
}

// Git sets GIT_DIR for an alias such as "!kwt" run in a linked worktree.
func TestExecUsesTargetRepositoryFromGitAlias(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell as the stay shell")
	}
	base := newShortTUITestRoot(t)
	initCommandTestConfig(t, base)
	source := newTUITestRepo(t)
	target := filepath.Join(base, "two")
	runTUITestGit(t, source, "worktree", "add", "-b", "two", target)
	log := filepath.Join(base, "log")
	probe := filepath.Join(base, "probe")
	require.NoError(t, os.WriteFile(probe, []byte("#!/bin/sh\ngit symbolic-ref --short HEAD >> \"$KWT_EXEC_LOG\"\n"), 0o700))
	t.Setenv("KWT_EXEC_LOG", log)
	t.Setenv("SHELL", probe)
	t.Setenv("GIT_DIR", filepath.Join(source, ".git"))

	require.NoError(t, executeInWorktree(t.Context(), &models.Worktree{Path: target}, &execArgs{
		stay: true, commandArgs: []string{probe},
	}, nil))

	got, err := os.ReadFile(log)
	require.NoError(t, err)
	require.Equal(t, "two\ntwo\n", string(got))
}

func TestExecRelativePortable(t *testing.T) {
	base := newShortTUITestRoot(t)
	initCommandTestConfig(t, base)
	source := newTUITestRepo(t)
	targetPath := filepath.Join(base, "project", "feature")
	require.NoError(t, os.MkdirAll(filepath.Dir(targetPath), 0755))
	runTUITestGit(t, source, "worktree", "add", "-b", "feature", targetPath)
	sub := filepath.Join("services", "api server")
	require.NoError(t, os.MkdirAll(filepath.Join(source, sub), 0755))
	marker := filepath.Join(base, "marker")
	t.Setenv("KWT_EXEC_TEST_MARKER", marker)
	t.Setenv("PWD", "stale")
	exe, err := os.Executable()
	require.NoError(t, err)
	parsed, err := parseExecArgs(execCmd, []string{"--relative", "--global", "feature", "--", exe, "-test.run=^TestExecRelativeHelper$", "--", "--relative"})
	require.NoError(t, err)
	require.True(t, parsed.relative)
	require.True(t, parsed.global)
	args := parsed.commandArgs
	t.Chdir(source)
	target, err := selectExecWorktree(t.Context(), &models.Config{}, "feature", false)
	require.NoError(t, err)
	run := func(relative bool) error {
		return executeInWorktree(t.Context(), target, &execArgs{relative: relative, commandArgs: args}, nil)
	}
	check := func(dir string, relative bool) {
		t.Helper()
		physical, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		got, err := os.ReadFile(marker)
		require.NoError(t, err)
		pwd := physical
		if !relative {
			pwd = os.Getenv("PWD")
		}
		require.Equal(t, physical+"\n--relative\n"+pwd, string(got))
		require.NoError(t, os.Remove(marker))
	}
	require.NoError(t, run(true))
	check(targetPath, true)
	t.Chdir(filepath.Join(source, sub))
	require.NoError(t, run(false))
	check(targetPath, false)
	require.Error(t, run(true))
	require.NoFileExists(t, marker)
	dest := filepath.Join(targetPath, sub)
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0755))
	require.NoError(t, os.WriteFile(dest, nil, 0600))
	require.Error(t, run(true))
	require.NoFileExists(t, marker)
	require.NoError(t, os.Remove(dest))
	require.NoError(t, os.Mkdir(dest, 0755))
	require.NoError(t, run(true))
	check(dest, true)
	global, err := selectExecWorktree(t.Context(), &models.Config{Worktree: models.WorktreeConfig{BaseDir: base}}, "feature", true)
	require.NoError(t, err)
	require.NoError(t, executeInWorktree(t.Context(), global, &execArgs{relative: true, commandArgs: args}, nil))
	check(dest, true)
	target.Generation = "00000000000000000000000000000000"
	require.ErrorContains(t, run(true), "generation")
	require.NoFileExists(t, marker)
}

func TestExecRelativeHelper(t *testing.T) {
	marker := os.Getenv("KWT_EXEC_TEST_MARKER")
	if marker == "" {
		return
	}
	dir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(marker, []byte(dir+"\n"+os.Args[len(os.Args)-1]+"\n"+os.Getenv("PWD")), 0600))
}

func TestExecRelativeShellAndSymlinks(t *testing.T) {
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
	reject := func() {
		t.Helper()
		require.Error(t, run("--relative", "--stay"))
		require.NoFileExists(t, marker)
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0755))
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
		`mv "$1" "$1.old" && ln -s "$2" "$1" && exit 23`, "sh", dest, base})
	require.ErrorContains(t, err, "outside worktree")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 23, exitErr.ExitCode())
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
	args := &execArgs{relative: true, commandArgs: []string{"git", "--version"}}
	err := executeInWorktree(t.Context(), foreign, args, nil)
	require.ErrorContains(t, err, "same repository")
	require.ErrorIs(t, err, shared.ErrWorktreeRepositoryMismatch)
	target.Generation = "00000000000000000000000000000000"
	err = executeInWorktree(t.Context(), target, args, nil)
	var condition *shared.ConditionError
	require.ErrorAs(t, err, &condition)
	require.Equal(t, shared.ReasonGenerationChanged, condition.Reason)
	require.Equal(t, target.Path, condition.Path)
}

func TestExecRelativeDuringConcurrentCreation(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	source := newTUITestRepo(t)
	targetPath := filepath.Join(newShortTUITestRoot(t), "feature")
	runTUITestGit(t, source, "worktree", "add", "-b", "feature", targetPath)
	t.Chdir(source)
	target, err := selectExecWorktree(t.Context(), &models.Config{}, "feature", false)
	require.NoError(t, err)

	gitDir := filepath.Join(source, ".git")
	reservation := flock.New(filepath.Join(gitDir, "kwt-worktree-create.lock"), flock.SetPermissions(0o600))
	require.NoError(t, reservation.Lock())
	t.Cleanup(func() { _ = reservation.Unlock() })
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "kwt-worktree-create.path"), []byte(filepath.Join(t.TempDir(), "other")), 0o600))

	marker := filepath.Join(t.TempDir(), "child")
	t.Setenv("KWT_EXEC_TEST_MARKER", marker)
	exe, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, executeInWorktree(t.Context(), target, &execArgs{relative: true, commandArgs: []string{exe, "-test.run=^TestExecRelativeHelper$", "--", "child"}}, nil))
	require.FileExists(t, marker)
}

func TestExecRelativeCompletion(t *testing.T) {
	source := newTUITestRepo(t)
	target := filepath.Join(newShortTUITestRoot(t), "feature")
	runTUITestGit(t, source, "worktree", "add", "-b", "feature-completion", target)
	t.Chdir(source)
	got, _ := execCmd.ValidArgsFunction(execCmd, []string{"--relative"}, "feature")
	require.Contains(t, completionValues(got), "feature-completion")
	got, _ = execCmd.ValidArgsFunction(execCmd, []string{"--relative", "feature-completion", "--"}, "feature")
	require.Empty(t, got)
}

func TestExecRelativeSourceWithoutGeneration(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	source := newTUITestRepo(t)
	targetPath := filepath.Join(newShortTUITestRoot(t), "feature")
	runTUITestGit(t, source, "worktree", "add", "-b", "feature", targetPath)
	t.Chdir(source)
	target, err := selectExecWorktree(t.Context(), &models.Config{}, "feature", false)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(source, ".git", "kwt-generation")))
	exe, err := os.Executable()
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "child")
	t.Setenv("KWT_EXEC_TEST_MARKER", marker)
	require.NoError(t, executeInWorktree(t.Context(), target, &execArgs{relative: true, commandArgs: []string{exe, "-test.run=^TestExecRelativeHelper$", "--", "child"}}, nil))
	require.FileExists(t, marker)
}

func TestExecRelativeStayPWD(t *testing.T) {
	initCommandTestConfig(t, t.TempDir())
	source := newTUITestRepo(t)
	targetPath := filepath.Join(newShortTUITestRoot(t), "feature")
	runTUITestGit(t, source, "worktree", "add", "-b", "feature", targetPath)
	t.Chdir(source)
	target, err := selectExecWorktree(t.Context(), &models.Config{}, "feature", false)
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "shell")
	t.Setenv("SHELL", exe)
	t.Setenv("KWT_EXEC_SHELL_PROBE", marker)
	t.Setenv("PWD", "stale")
	require.NoError(t, executeInWorktree(t.Context(), target, &execArgs{relative: true, stay: true, commandArgs: []string{exe, "-test.run=^TestExecRelativeHelper$"}}, nil))
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	physical, err := filepath.EvalSymlinks(targetPath)
	require.NoError(t, err)
	require.Equal(t, physical, string(got))
}

// tokenProbe writes a shell script that records the kwt tokens it can see.
func tokenProbe(t *testing.T) (script, seen string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX shell script")
	}
	dir := t.TempDir()
	script, seen = filepath.Join(dir, "probe"), filepath.Join(dir, "seen")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho \"[$KWT_GITHUB_TOKEN$CUSTOM_FLEET_TOKEN]\" >> '"+seen+"'\n"), 0700))
	t.Setenv("KWT_GITHUB_TOKEN", "github-secret")
	t.Setenv("CUSTOM_FLEET_TOKEN", "fleet-secret")
	t.Setenv("SHELL", script)
	return script, seen
}

func TestExecHidesCredentials(t *testing.T) {
	script, seen := tokenProbe(t)
	protected := credentials.ProtectedNames(&models.Config{Fleet: models.FleetConfig{TokenEnv: "CUSTOM_FLEET_TOKEN"}})

	require.NoError(t, executeInWorktree(t.Context(), &models.Worktree{Path: t.TempDir()}, &execArgs{stay: true, commandArgs: []string{script}}, protected))

	got, err := os.ReadFile(seen)
	require.NoError(t, err)
	require.Equal(t, "[]\n[]\n", string(got), "the command and the shell that follows it")
}

func TestCdShellHidesCredentials(t *testing.T) {
	_, seen := tokenProbe(t)
	initCommandTestConfig(t, t.TempDir())
	viper.Set("cd.launch_shell", true)
	viper.Set("fleet.token_env", "CUSTOM_FLEET_TOKEN")
	t.Setenv("KWT_CD_SHIM", "")
	repo := newTUITestRepo(t)
	runTUITestGit(t, repo, "worktree", "add", "-b", "feature", filepath.Join(newShortTUITestRoot(t), "feature"))
	t.Chdir(repo)
	cmd, _, _ := fleetTestCommand()

	require.NoError(t, runCd(cmd, []string{"feature"}))

	got, err := os.ReadFile(seen)
	require.NoError(t, err)
	require.Equal(t, "[]\n", string(got))
}
