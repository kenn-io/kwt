package cmd

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/require"
)

// The fake executable is the only tmux on PATH, including for the canonical
// KWT socket, so this test cannot inspect or terminate a real session.
func TestTmuxKillConfirmationFlags(t *testing.T) {
	for _, tc := range []struct {
		name, flag, input               string
		terminal                        bool
		wantPrompt, wantKill, wantError bool
	}{
		{name: "default rejects", terminal: true, input: "n\n", wantPrompt: true},
		{name: "default confirms", terminal: true, input: "y\n", wantPrompt: true, wantKill: true},
		{name: "input ends", terminal: true, input: "\x04", wantPrompt: true, wantError: true},
		{name: "not a terminal", input: "y\n", wantError: true},
		{name: "yes", flag: "--yes", wantKill: true},
		{name: "legacy force", flag: "--force", wantKill: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdin io.Reader = strings.NewReader(tc.input)
			if tc.terminal {
				if runtime.GOOS == "windows" {
					t.Skip("pseudo-terminals are POSIX-only")
				}
				controller, terminal, err := pty.Open()
				require.NoError(t, err)
				t.Cleanup(func() { _ = controller.Close(); _ = terminal.Close() })
				_, err = controller.WriteString(tc.input)
				require.NoError(t, err)
				stdin = terminal
			}
			output, calls, err := runSyntheticTmuxKill(t, stdin, "a1b2c3d4", tc.flag)
			require.Equal(t, tc.wantError, err != nil, output)
			require.Equal(t, tc.wantPrompt, strings.Contains(output, "Are you sure?"), output)
			wantCalls := ""
			if tc.wantKill {
				wantCalls = "kwt-wt-work-a1b2c3d4\n"
			}
			require.Equal(t, wantCalls, calls)
		})
	}
}

func TestTmuxKillYesPreservesInteractiveSelection(t *testing.T) {
	output, calls, err := runSyntheticTmuxKill(t, strings.NewReader(""), "work", "--yes")
	// An unset TERM makes finder initialization fail even with a controlling TTY.
	require.Error(t, err, output)
	require.Contains(t, output, "cannot open the session picker")
	require.Empty(t, calls)
}

func runSyntheticTmuxKill(t *testing.T, stdin io.Reader, pattern, flag string) (string, string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("synthetic tmux uses a POSIX shell")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	script := `#!/bin/sh
[ "$1" != -u ] || shift
if [ "$1" = kill-session ] || [ "$3" = kill-session ]; then
  for arg do target=$arg; done
  printf '%s\n' "${target#=}" >> "$KWT_FAKE_LOG"
fi
if [ "$1" = "-L" ]; then
  shift 2
else
  exit 0
fi
case "$1" in
  list-panes)
    printf 'kwt-wt-work-a1b2c3d4\0371\0371\0370\03711\037%%1\0370\037\037sh\037/tmp\n'
    printf 'kwt-wt-work-e5f6a7b8\0371\0371\0370\03711\037%%2\0370\037\037sh\037/tmp\n'
    ;;
  has-session|kill-session) exit 0 ;;
  *) exit 1 ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700))
	args := []string{"tmux", "kill", pattern}
	if flag != "" {
		args = append(args, flag)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKwtHelperProcess$")
	cmd.Env = append(os.Environ(), "PATH="+dir, "KWT_HOME="+filepath.Join(dir, "home"),
		"KWT_FAKE_LOG="+logPath, "TERM=", "KWT_TEST_ARGS="+strings.Join(args, "\n"))
	cmd.Stdin = stdin
	output, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "helper timed out: %s", output)
	calls, readErr := os.ReadFile(logPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	return string(output), string(calls), err
}
