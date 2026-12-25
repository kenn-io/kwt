package cmdtest

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// SessionEnv isolates kwt home and tmux's socket directory. The socket
// directory is short because Unix socket paths are limited to about 100
// bytes.
type SessionEnv struct {
	Home   string
	Tmpdir string
}

func NewSessionEnv(t *testing.T) SessionEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux is POSIX-only")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not found in PATH")
	}
	tmpdir, err := os.MkdirTemp("/tmp", "kws")
	require.NoError(t, err)
	env := SessionEnv{Home: t.TempDir(), Tmpdir: tmpdir}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		for _, name := range []string{"default", "kwt", "other"} {
			_ = env.Tmux(ctx, "-L", name, "kill-server").Run()
		}
		_ = os.RemoveAll(tmpdir)
	})
	return env
}

func (e SessionEnv) Environ(extra ...string) []string {
	env := append(os.Environ(), "KWT_HOME="+e.Home, "TMUX_TMPDIR="+e.Tmpdir)
	return append(env, extra...)
}

func (e SessionEnv) Tmux(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "tmux", append([]string{"-f", os.DevNull}, args...)...)
	cmd.Env = e.Environ()
	return cmd
}

func (e SessionEnv) MustTmux(t *testing.T, args ...string) string {
	t.Helper()
	output, err := e.Tmux(t.Context(), args...).CombinedOutput()
	require.NoError(t, err, string(output))
	return strings.TrimSpace(string(output))
}

func SessionStartPayload(conversation string) string {
	return `{"session_id":"` + conversation + `","transcript_path":"/tmp/` + conversation +
		`.jsonl","cwd":"/tmp","permission_mode":"plan","hook_event_name":"SessionStart","source":"startup"}`
}
