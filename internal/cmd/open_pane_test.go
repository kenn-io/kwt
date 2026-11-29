package cmd

import (
	"context"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("HISTFILE", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("KWT_HOME", filepath.Join(home, "kwt"))
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	socketDir, err := os.MkdirTemp("/tmp", "kwtp-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "socket,private")
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "tmux", append([]string{"-f", os.DevNull, "-S", socket}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() {
		_ = exec.CommandContext(context.WithoutCancel(t.Context()), "tmux", "-S", socket, "kill-server").Run()
	})
	caller := run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "fixture")
	run("set-option", "-t", "fixture", "default-shell", "/bin/sh")
	marker := filepath.Join(home, "default-command-ran")
	run("set-option", "-t", "fixture", "default-command", "touch "+marker)
	run("new-window", "-d", "-t", "fixture", "-n", "other", "exec /bin/sh")
	run("select-window", "-t", "fixture:other")
	t.Setenv("TMUX", socket+",123,0")
	t.Setenv("TMUX_PANE", caller)
	target := t.TempDir()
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
	require.NoFileExists(t, marker)
	agentMarker := filepath.Join(home, "agent-started")
	cfg := &CommandContext{Config: &models.Config{Agents: map[string]string{"demo": "touch " + agentMarker}}}
	require.NoError(t, runOpenPane(t.Context(), cfg, []string{"feature-branch"}, "demo", true))
	require.Eventually(t, func() bool { _, err := os.Stat(agentMarker); return err == nil }, 5*time.Second, 50*time.Millisecond)
	require.Contains(t, run("list-panes", "-t", caller, "-F", "#{@kwt_pane_agent}"), "demo")
	require.NoFileExists(t, marker)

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

func TestOpenPaneFlagConflicts(t *testing.T) {
	pane := openCmd.Flags().Lookup("pane")
	require.NoError(t, pane.Value.Set("true"))
	pane.Changed = true
	t.Cleanup(func() { _ = pane.Value.Set("false"); pane.Changed = false })
	for _, name := range []string{"layout", "select-layout", "start-session", "json", "expected-repository", "expected-registration", "expected-generation", "expected-session"} {
		t.Run(name, func(t *testing.T) {
			flag := openCmd.Flags().Lookup(name)
			flag.Changed = true
			defer func() { flag.Changed = false }()
			require.Error(t, openCmd.ValidateFlagGroups())
		})
	}
}

func TestOpenAgentRequiresPane(t *testing.T) {
	cmd, _, _ := fleetTestCommand()
	markCommandFlagsChanged(t, cmd, "agent")
	require.ErrorContains(t, runOpenWithContext(cmd, nil, &CommandContext{Config: &models.Config{}}), "--agent requires --pane")
}
