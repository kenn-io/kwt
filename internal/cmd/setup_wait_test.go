package cmd

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/lifecycle"
	dashboard "go.kenn.io/kwt/internal/tui"
	"go.kenn.io/kwt/pkg/models"
)

// replaceStderr sends this process's stderr to a pipe. The returned function
// restores stderr and closes this process's end, so the reader reaches EOF once
// every child that inherited it has exited.
func replaceStderr(t *testing.T) (*bufio.Reader, func()) {
	t.Helper()
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	original := os.Stderr
	os.Stderr = writer
	restore := func() {
		os.Stderr = original
		_ = writer.Close()
	}
	t.Cleanup(func() {
		restore()
		_ = reader.Close()
	})
	return bufio.NewReader(reader), restore
}

func readUntilLine(t *testing.T, reader *bufio.Reader, want string) string {
	t.Helper()
	var seen strings.Builder
	for {
		line, err := reader.ReadString('\n')
		seen.WriteString(line)
		if strings.TrimSpace(line) == want {
			return seen.String()
		}
		require.NoError(t, err, "never saw %q in: %s", want, seen.String())
	}
}

// addWithSetup runs kwt add -b in a new repository with these setup commands.
func addWithSetup(t *testing.T, commands ...string) (path string, run func() error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("setup commands use a POSIX shell")
	}
	resetFleetCommandDeps(t)
	resetAddCommandFlags(t)
	repo := newTUITestRepo(t)
	initCommandTestConfig(t, t.TempDir())
	t.Chdir(repo)
	addBranch, addNoLaunch = true, true
	viper.Set("repository_settings", []models.RepositorySetting{{Repository: repo, SetupCommands: commands}})
	path = filepath.Join(t.TempDir(), "worktree")
	cmd, _, _ := fleetTestCommand()
	return path, func() error { return runAdd(cmd, []string{"topic", path}) }
}

func TestAddStreamsSetupCommandsWhileTheyRun(t *testing.T) {
	const command = "mkfifo gate && echo out && echo err >&2 && read line < gate && echo finished $line"
	path, run := addWithSetup(t, "exit 4", command)
	stderr, restore := replaceStderr(t)
	done := make(chan error, 1)
	go func() { done <- run() }()

	// The command blocks on the gate, so seeing this output proves that neither
	// it nor the earlier failure was held back until setup ended.
	seen := readUntilLine(t, stderr, "err")
	assert.Contains(t, seen, "exit 4: exit status 4\n")
	assert.Contains(t, seen, command)
	assert.Less(t, strings.Index(seen, command), strings.Index(seen, "\nout\n"))
	require.NoError(t, os.WriteFile(filepath.Join(path, "gate"), []byte("now\n"), 0o600))

	require.NoError(t, <-done)
	restore()
	rest, err := io.ReadAll(stderr)
	require.NoError(t, err)
	assert.Contains(t, string(rest), "finished now\n")
}

func TestAddDoesNotWaitForBackgroundSetupProcess(t *testing.T) {
	path, run := addWithSetup(t,
		"mkfifo gate; { read line < gate; echo background $line; } &",
		"touch second-ran",
	)
	stderr, restore := replaceStderr(t)

	require.NoError(t, run())

	assert.FileExists(t, filepath.Join(path, "second-ran"))
	restore()
	// Only now can the background process finish. It still owns the output.
	require.NoError(t, os.WriteFile(filepath.Join(path, "gate"), []byte("done\n"), 0o600))
	rest, err := io.ReadAll(stderr)
	require.NoError(t, err)
	assert.Contains(t, string(rest), "background done\n")
}

func TestDashboardCreateReportsSetupProblemsWithoutWritingToTheScreen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setup commands use a POSIX shell")
	}
	resetFleetCommandDeps(t)
	isolateCommandTestHome(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo := newTUITestRepo(t)
	create := func(branch string, commands ...string) (string, error) {
		cfg := &models.Config{
			Worktree:           models.WorktreeConfig{BaseDir: filepath.Join(t.TempDir(), "worktrees"), AutoMkdir: true},
			RepositorySettings: []models.RepositorySetting{{Repository: repo, SetupCommands: commands}},
		}
		backend := newTUIBackendWithLaunchDir(cfg, "")
		stubTUITargetConfig(backend, cfg)
		return backend.CreateWorktree(t.Context(), dashboard.Row{
			Entry: &discovery.GlobalWorktreeEntry{Branch: "main", Path: repo},
		}, branch, "")
	}
	stderr, restore := replaceStderr(t)

	_, err := create("works", "echo noise; echo noise >&2")
	require.NoError(t, err)
	path, err := create("breaks", "echo noise; exit 3", "touch second-ran")

	require.ErrorContains(t, err, "exit 3")
	var refresh interface{ RefreshRequired() bool }
	require.ErrorAs(t, err, &refresh)
	assert.True(t, refresh.RefreshRequired(), "the worktree exists, so the dashboard must list it")
	assert.FileExists(t, filepath.Join(path, "second-ran"))
	restore()
	screen, err := io.ReadAll(stderr)
	require.NoError(t, err)
	assert.Empty(t, string(screen))
}

func TestAddSaysWhichProjectItWaitsFor(t *testing.T) {
	binary, _ := buildDaemonTestBinaries(t)
	home, err := filepath.EvalSymlinks(newDaemonTestHome(t, validDaemonConfig))
	require.NoError(t, err)
	repo := newTUITestRepo(t)
	mainPath, err := git.New(repo).GetMainRepositoryPath()
	require.NoError(t, err)
	expansion, err := kwt.CaptureExpansionContext()
	require.NoError(t, err)
	claim, err := lifecycle.ObserveProjectClaim(t.Context(), home, mainPath, expansion)
	require.NoError(t, err)
	release, err := lifecycle.AcquireRequiredProjectClaim(t.Context(), home, claim)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "add", "-b", "--no-launch", "topic", filepath.Join(t.TempDir(), "topic"))
	command.Dir = repo
	command.Env = append(os.Environ(), "KWT_HOME="+home)
	stderr, err := command.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())
	reader := bufio.NewReader(stderr)
	line, readErr := reader.ReadString('\n')
	require.NoError(t, release())
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)

	require.NoError(t, command.Wait(), string(rest))
	require.NoError(t, readErr)
	assert.Contains(t, line, "waiting for")
	assert.Contains(t, line, mainPath)
}
