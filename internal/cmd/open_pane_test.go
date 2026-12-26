package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
)

func TestOpenPaneTcshLoginAgent(t *testing.T) {
	tcsh, err := exec.LookPath("tcsh")
	if err != nil {
		t.Skip("tcsh unavailable")
	}
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux unavailable")
	}
	binary := buildDaemonTestBinary(t, cmdtest.Build{Name: "kwt"})
	home := t.TempDir()
	env := cmdtest.NewSessionEnv(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("KWT_HOME", env.Home)
	t.Setenv("TMUX_TMPDIR", env.Tmpdir)
	t.Setenv("TMUX", "")
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(name, "")
	}
	// The server starts without the login-only agent directory in its PATH.
	t.Setenv("PATH", "/usr/bin:/bin:"+filepath.Dir(tmux))
	bin := filepath.Join(home, "login-bin")
	require.NoError(t, os.Mkdir(bin, 0700))
	marker := filepath.Join(home, "agent-started")
	require.NoError(t, os.WriteFile(filepath.Join(home, ".login"), []byte("setenv PATH "+bin+":$PATH\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "kwt-synthetic-tcsh-agent"), []byte("#!/bin/sh\nprintf started > "+marker+"\n"), 0700))
	// Verify the fixture independently using tcsh's login-shell argv[0].
	login := exec.CommandContext(t.Context(), tcsh, "-i", "-c", "kwt-synthetic-tcsh-agent")
	login.Args[0] = "-" + filepath.Base(tcsh)
	login.Env = env.Environ()
	output, err := login.CombinedOutput()
	require.NoError(t, err, string(output))
	require.FileExists(t, marker)
	require.NoError(t, os.Remove(marker))
	target := cmdtest.NewRepoAt(t, filepath.Join(t.TempDir(), "worktree"))
	config := fmt.Sprintf("[agents]\ndemo = 'kwt-synthetic-tcsh-agent'\n\n[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = %q\n", target)
	require.NoError(t, os.WriteFile(filepath.Join(env.Home, "config.toml"), []byte(config), 0600))
	caller := env.MustTmux(t, "-L", "default", "new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "fixture", "exec /bin/sh")
	env.MustTmux(t, "-L", "default", "set-option", "-t", "fixture", "default-shell", tcsh)
	socket := filepath.Join(env.Tmpdir, "tmux-"+fmt.Sprint(os.Getuid()), "default")
	cmd := exec.CommandContext(t.Context(), binary, "open", target, "--pane", "--agent", "demo")
	cmd.Env = env.Environ("TMUX="+socket+",123,0", "TMUX_PANE="+caller)
	output, err = cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil }, 5*time.Second, 50*time.Millisecond, "agent from tcsh .login PATH did not start")
}
