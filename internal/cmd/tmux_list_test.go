package cmd

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tmuxListHelper runs kwt tmux list in a child process whose only tmux is a
// shell script stub.
func tmuxListHelper(t *testing.T, stub string, args ...string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("synthetic tmux uses a POSIX shell")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tmux"), []byte("#!/bin/sh\n"+stub+"\n"), 0700))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKwtHelperProcess$")
	cmd.Env = append(os.Environ(), "PATH="+dir, "KWT_HOME="+filepath.Join(dir, "home"),
		"KWT_TEST_ARGS="+strings.Join(append([]string{"tmux", "list"}, args...), "\n"))
	return cmd
}

func TestTmuxListWatchRestoresCursorOnInterrupt(t *testing.T) {
	cmd := tmuxListHelper(t, "exit 0", "--watch")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	reader := bufio.NewReader(stdout)
	for {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		if strings.Contains(line, "Ctrl+C") {
			break
		}
	}

	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	rest, err := io.ReadAll(reader)
	require.NoError(t, err)
	_ = cmd.Wait()

	assert.Contains(t, string(rest), "\033[?25h")
	assert.Equal(t, 130, cmd.ProcessState.ExitCode())
}

func TestTmuxListWatchRefusesMachineFormats(t *testing.T) {
	for _, format := range []string{"--json", "--csv"} {
		t.Run(format, func(t *testing.T) {
			// Failing to list sessions ends the watch if it starts anyway.
			output, err := tmuxListHelper(t, "exit 1", "--watch", format).CombinedOutput()

			require.Error(t, err)
			assert.NotContains(t, string(output), "\033[?25l")
			assert.Contains(t, string(output), strings.TrimPrefix(format, "--"))
		})
	}
}
