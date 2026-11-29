package cmd

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
)

func TestOpenPaneRequiresTmux(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	flag := openCmd.Flags().Lookup("pane")
	require.NotNil(t, flag, "open must offer pane mode")
	require.NoError(t, flag.Value.Set("true"))
	flag.Changed = true
	t.Cleanup(func() { _ = flag.Value.Set("false"); flag.Changed = false })
	err := runOpenWithContext(openCmd, []string{"dummy-branch"}, &CommandContext{Config: &models.Config{}})
	require.ErrorContains(t, err, "--pane requires running inside tmux")
}

func TestOpenPaneUsesCallerWindowAndPlainShell(t *testing.T) {
	env := newSessionEnv(t)
	home := env.home
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("HISTFILE", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("KWT_HOME", filepath.Join(home, "kwt"))
	t.Setenv("TMUX_TMPDIR", env.tmpdir)
	socket := filepath.Join(env.tmpdir, "tmux-"+fmt.Sprint(os.Getuid()), "default")
	run := func(args ...string) string { return env.mustTmux(t, append([]string{"-L", "default"}, args...)...) }
	caller := run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "fixture")
	run("set-option", "-t", "fixture", "default-shell", "/bin/sh")
	marker := filepath.Join(home, "default-command-ran")
	run("set-option", "-t", "fixture", "default-command", "touch "+marker)
	run("new-window", "-d", "-t", "fixture", "-n", "other", "exec /bin/sh")
	run("select-window", "-t", "fixture:other")
	t.Setenv("TMUX", socket+",123,0")
	t.Setenv("TMUX_PANE", caller)
	target := filepath.Join(t.TempDir(), "work#{session_name};")
	require.NoError(t, os.Mkdir(target, 0700))
	original := discoverOpenWorktree
	discoverOpenWorktree = func(path string, _ []models.Project) (*discovery.GlobalWorktreeEntry, error) {
		require.Equal(t, "feature-branch", path)
		return &discovery.GlobalWorktreeEntry{Path: target, RepositoryInfo: &url.RepositoryInfo{}}, nil
	}
	t.Cleanup(func() { discoverOpenWorktree = original })
	require.NoError(t, runOpenPane(t.Context(), &CommandContext{Config: &models.Config{}}, []string{"feature-branch"}, "", false))
	require.Equal(t, "other", run("display-message", "-p", "-t", "fixture", "#{window_name}"))
	panes := run("list-panes", "-t", caller, "-F", "#{pane_id} #{pane_start_path} #{pane_current_command}")
	require.Len(t, strings.Split(panes, "\n"), 2)
	require.Contains(t, panes, target)
	newPane := strings.Split(run("list-panes", "-t", caller, "-F", "#{pane_id}"), "\n")[1]
	start := run("display-message", "-p", "-t", newPane, "#{pane_start_command}")
	require.Contains(t, start, "/bin/sh")
	require.Contains(t, start, "-l")
	require.NotContains(t, start, `exec "$SHELL"`)
	require.NoFileExists(t, marker)
	agentMarker := filepath.Join(home, "agent-started")
	cfg := &CommandContext{Config: &models.Config{Agents: map[string]string{"demo": "touch " + agentMarker}}}
	require.NoError(t, runOpenPane(t.Context(), cfg, []string{"feature-branch"}, "demo", true))
	require.Eventually(t, func() bool { _, err := os.Stat(agentMarker); return err == nil }, 5*time.Second, 50*time.Millisecond)
	require.Contains(t, run("list-panes", "-t", caller, "-F", "#{@kwt_pane_agent}"), "demo")
	require.NoFileExists(t, marker)

	// A transport failure after the split must leave the new pane usable.
	tmuxPath, err := exec.LookPath("tmux")
	require.NoError(t, err)
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nif [ \"$4\" = send-keys ]; then exit 1; fi\nexec \"" + tmuxPath + "\" \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte(wrapper), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	err = runOpenPane(t.Context(), cfg, []string{"feature-branch"}, "demo", true)
	require.ErrorContains(t, err, "new pane remains open")
	require.Len(t, strings.Split(run("list-panes", "-t", caller, "-F", "#{pane_id}"), "\n"), 4)
}

func TestOpenPaneRejectsInvalidAgentAndDirectory(t *testing.T) {
	t.Setenv("TMUX", "/tmp/dummy,1,0")
	t.Setenv("TMUX_PANE", "%1")
	workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
	cfg := &CommandContext{Config: &models.Config{Workspaces: []models.Workspace{workspace}, Agents: map[string]string{"blank": "  "}}}
	for _, agent := range []string{"", "missing", "blank"} {
		require.Error(t, runOpenPane(t.Context(), cfg, []string{"dummy"}, agent, true))
	}
	require.ErrorContains(t, runOpenPane(t.Context(), cfg, []string{workspace.Path}, "", false), "Git worktree")
	t.Setenv("TMUX_PANE", "invalid")
	require.ErrorContains(t, runOpenPane(t.Context(), cfg, nil, "", false), "requires running inside tmux")
}

func TestOpenAgentRequiresPane(t *testing.T) {
	cmd, _, _ := fleetTestCommand()
	markCommandFlagsChanged(t, cmd, "agent")
	require.ErrorContains(t, runOpenWithContext(cmd, nil, &CommandContext{Config: &models.Config{}}), "--agent requires --pane")
}
