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
	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/internal/registry"
	"go.kenn.io/kwt/internal/tmuxrestore"
	"go.kenn.io/kwt/internal/url"
	"go.kenn.io/kwt/pkg/models"
	shared "go.kenn.io/kwt/worktree"
)

type paneFixture struct {
	home, target, caller, generation string
	run                              func(...string) string
	selectedGeneration               *string
}

func newPaneFixture(t *testing.T) paneFixture {
	t.Helper()
	env := newSessionEnv(t)
	home := env.home
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("HISTFILE", os.DevNull)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("KWT_HOME", filepath.Join(home, "kwt"))
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(name, "")
	}
	t.Setenv("TMUX_TMPDIR", env.tmpdir)
	socket := filepath.Join(env.tmpdir, "tmux-"+fmt.Sprint(os.Getuid()), "default")
	run := func(args ...string) string { return env.mustTmux(t, append([]string{"-L", "default"}, args...)...) }
	caller := run("new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "fixture")
	run("set-option", "-t", "fixture", "default-shell", "/bin/sh")
	run("new-window", "-d", "-t", "fixture", "-n", "other", "exec /bin/sh")
	run("select-window", "-t", "fixture:other")
	t.Setenv("TMUX", socket+",123,0")
	t.Setenv("TMUX_PANE", caller)
	target := filepath.Join(t.TempDir(), "work#{session_name};")
	cmdtest.NewRepoAt(t, target)
	generation, err := cmdtest.OpenWorktrees(t, git.New(target)).EnsureIdentity(t.Context(), target, shared.IdentityPolicy{FileName: "kwt-generation", Generate: true})
	require.NoError(t, err)
	selectedGeneration := generation
	original := discoverOpenWorktree
	discoverOpenWorktree = func(path string, _ []models.Project) (*discovery.GlobalWorktreeEntry, error) {
		require.Equal(t, "feature-branch", path)
		return &discovery.GlobalWorktreeEntry{Path: target, Generation: selectedGeneration, RepositoryInfo: &url.RepositoryInfo{}}, nil
	}
	t.Cleanup(func() { discoverOpenWorktree = original })
	return paneFixture{home: home, target: target, caller: caller, run: run, generation: generation, selectedGeneration: &selectedGeneration}
}

func TestOpenPaneIdentityAndCaller(t *testing.T) {
	f := newPaneFixture(t)
	run, caller := f.run, f.caller
	*f.selectedGeneration = "fedcba9876543210fedcba9876543210"
	require.ErrorContains(t, runOpenPane(t.Context(), &cli.CommandContext{Config: &models.Config{}}, []string{"feature-branch"}, "", false), "generation_changed")
	require.Len(t, strings.Split(run("list-panes", "-t", caller, "-F", "#{pane_id}"), "\n"), 1)
	*f.selectedGeneration = f.generation
	t.Setenv("TMUX_PANE", "%999999")
	require.ErrorContains(t, runOpenPane(t.Context(), &cli.CommandContext{Config: &models.Config{}}, []string{"feature-branch"}, "", false), "invoking tmux pane %999999")
	t.Setenv("TMUX_PANE", caller)
}

func TestOpenPaneRedactsSplitFailure(t *testing.T) {
	f := newPaneFixture(t)
	run, caller := f.run, f.caller
	// A real split failure must retain tmux's diagnostic without exposing the agent.
	run("resize-window", "-t", caller, "-y", "1")
	secretCommand := "printf synthetic-secret-119; sleep 30"
	failCfg := &cli.CommandContext{Config: &models.Config{Agents: map[string]string{"demo": secretCommand}}}
	splitErr := runOpenPane(t.Context(), failCfg, []string{"feature-branch"}, "demo", true)
	var tmuxErr *tmuxrestore.CommandError
	require.ErrorAs(t, splitErr, &tmuxErr)
	require.Equal(t, "split-window", tmuxErr.Args[0])
	require.NotEmpty(t, tmuxErr.Stderr)
	require.ErrorContains(t, splitErr, tmuxErr.Stderr)
	require.NotContains(t, splitErr.Error(), "synthetic-secret-119")
}

func TestOpenPaneShellStartup(t *testing.T) {
	t.Run("startup read", func(t *testing.T) {
		f := newPaneFixture(t)
		run, caller, home := f.run, f.caller, f.home
		// The shell startup read must consume the user's answer, not the agent command.
		ready := filepath.Join(home, "startup-ready")
		started := filepath.Join(home, "startup-agent")
		answerFile := filepath.Join(home, "startup-answer")
		wrapperShell := filepath.Join(home, "startup-shell")
		require.NoError(t, os.WriteFile(wrapperShell, []byte("#!/bin/sh\nprintf ready > "+ready+"\nread -r answer\nprintf %s \"$answer\" > "+answerFile+"\nexec /bin/sh \"$@\"\n"), 0700))
		run("set-option", "-t", "fixture", "default-shell", wrapperShell)
		startupCfg := &cli.CommandContext{Config: &models.Config{Agents: map[string]string{"demo": "printf started > " + started + "; sleep 30;"}}}
		require.NoError(t, runOpenPane(t.Context(), startupCfg, []string{"feature-branch"}, "demo", true))
		require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil }, 5*time.Second, 50*time.Millisecond)
		startupPane := strings.Split(run("list-panes", "-t", caller, "-F", "#{pane_id}"), "\n")[1]
		run("send-keys", "-t", startupPane, "answer", "Enter")
		require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 3*time.Second, 50*time.Millisecond)
		answer, err := os.ReadFile(answerFile)
		require.NoError(t, err)
		require.Equal(t, "answer", string(answer))
		run("kill-pane", "-t", startupPane)
	})
	t.Run("login profile", func(t *testing.T) {
		// The configured command must find executables added only by a login profile.
		if _, err := os.Stat("/bin/zsh"); err != nil {
			t.Skip("/bin/zsh unavailable")
		}
		f := newPaneFixture(t)
		run, caller, home := f.run, f.caller, f.home
		profile := filepath.Join(home, "zsh-profile")
		bin := filepath.Join(home, "login-bin")
		require.NoError(t, os.MkdirAll(profile, 0700))
		require.NoError(t, os.MkdirAll(bin, 0700))
		loginMarker := filepath.Join(home, "login-agent")
		require.NoError(t, os.WriteFile(filepath.Join(profile, ".zprofile"), []byte("export PATH="+bin+":$PATH\n"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(bin, "kwt-synthetic-login-agent"), []byte("#!/bin/sh\nprintf started > "+loginMarker+"\nsleep 30\n"), 0700))
		run("set-environment", "-t", "fixture", "ZDOTDIR", profile)
		run("set-option", "-t", "fixture", "default-shell", "/bin/zsh")
		loginCfg := &cli.CommandContext{Config: &models.Config{Agents: map[string]string{"demo": "kwt-synthetic-login-agent"}}}
		require.NoError(t, runOpenPane(t.Context(), loginCfg, []string{"feature-branch"}, "demo", true))
		require.Eventually(t, func() bool { _, err := os.Stat(loginMarker); return err == nil }, 5*time.Second, 50*time.Millisecond, "agent from login-profile PATH did not start")
		loginPane := strings.Split(run("list-panes", "-t", caller, "-F", "#{pane_id}"), "\n")[1]
		run("kill-pane", "-t", loginPane)
		run("set-environment", "-u", "-t", "fixture", "ZDOTDIR")
	})
}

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
	env := newSessionEnv(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("KWT_HOME", env.home)
	t.Setenv("TMUX_TMPDIR", env.tmpdir)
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
	login.Env = env.environ()
	output, err := login.CombinedOutput()
	require.NoError(t, err, string(output))
	require.FileExists(t, marker)
	require.NoError(t, os.Remove(marker))
	target := cmdtest.NewRepoAt(t, filepath.Join(t.TempDir(), "worktree"))
	config := fmt.Sprintf("[agents]\ndemo = 'kwt-synthetic-tcsh-agent'\n\n[[projects]]\nrepository = 'github.com/acme/widget'\nname = 'widget'\npath = %q\n", target)
	require.NoError(t, os.WriteFile(filepath.Join(env.home, "config.toml"), []byte(config), 0600))
	caller := env.mustTmux(t, "-L", "default", "new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "fixture", "exec /bin/sh")
	env.mustTmux(t, "-L", "default", "set-option", "-t", "fixture", "default-shell", tcsh)
	socket := filepath.Join(env.tmpdir, "tmux-"+fmt.Sprint(os.Getuid()), "default")
	cmd := exec.CommandContext(t.Context(), binary, "open", target, "--pane", "--agent", "demo")
	cmd.Env = env.environ("TMUX="+socket+",123,0", "TMUX_PANE="+caller)
	output, err = cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	require.Eventually(t, func() bool { _, err := os.Stat(marker); return err == nil }, 5*time.Second, 50*time.Millisecond, "agent from tcsh .login PATH did not start")
}

func TestOpenPaneUsesCallerWindowAndPlainShell(t *testing.T) {
	f := newPaneFixture(t)
	run, caller, target := f.run, f.caller, f.target
	// A multiline value can look like a name to show-environment's text parser.
	run("set-environment", "-g", "DUMMY_MULTILINE", "value\nVSCODE_FAKE;=value")
	// Without VS Code's askpass inputs, GIT_ASKPASS is the caller's own helper.
	run("set-environment", "-g", "GIT_ASKPASS", "/usr/libexec/own-askpass")
	require.NoError(t, runOpenPane(t.Context(), &cli.CommandContext{Config: &models.Config{}}, []string{"feature-branch"}, "", false))
	panes := run("list-panes", "-t", caller, "-F", "#{pane_id} #{pane_start_path}")
	require.Len(t, strings.Split(panes, "\n"), 2)
	require.Contains(t, panes, target)
	newPane := strings.Split(run("list-panes", "-t", caller, "-F", "#{pane_id}"), "\n")[1]
	start := run("display-message", "-p", "-t", newPane, "#{pane_start_command}")
	require.Contains(t, start, "/bin/sh -l")
	require.Contains(t, start, "VSCODE_FAKE;")
	require.NotContains(t, start, "GIT_ASKPASS")
}

func TestOpenPaneMasksEnvironment(t *testing.T) {
	f := newPaneFixture(t)
	run, home := f.run, f.home
	run("set-environment", "-g", "KWT_GITHUB_TOKEN", "synthetic-global")
	run("set-environment", "-t", "fixture", "kwt_fleet_token", "synthetic-session")
	run("set-environment", "-t", "fixture", "CuStOm_SeCrEt", "synthetic-custom")
	run("set-environment", "-t", "fixture", "ORDINARY_VALUE", "preserved")
	run("set-environment", "-t", "fixture", "EDITOR", "session-editor")
	run("set-environment", "-t", "fixture", "VIRTUAL_ENV", "session-venv")
	run("set-environment", "-t", "fixture", "VSCODE_GIT_ASKPASS_NODE", "synthetic-launcher")
	run("set-environment", "-g", "GIT_ASKPASS", "/vscode-server/extensions/git/dist/askpass.sh")
	agentMarker := filepath.Join(home, "agent-started")
	agentTemp := agentMarker + ".tmp"
	// Write to a sibling temp file and rename so polling never observes an
	// empty file created by shell redirection before printf writes to it.
	cfg := &cli.CommandContext{Config: &models.Config{Fleet: models.FleetConfig{TokenEnv: "CUSTOM_SECRET"}, Agents: map[string]string{"demo;": "printf '#{session_name},%s,%s,%s,%s,%s,%s,%s,%s' \"${KWT_GITHUB_TOKEN-unset}\" \"${kwt_fleet_token-unset}\" \"${CuStOm_SeCrEt-unset}\" \"$ORDINARY_VALUE\" \"${EDITOR-unset}\" \"${VIRTUAL_ENV-unset}\" \"${VSCODE_GIT_ASKPASS_NODE-unset}\" \"${GIT_ASKPASS-unset}\" > " + agentTemp + " && mv " + agentTemp + " " + agentMarker + "; sleep 30;"}}}
	require.NoError(t, runOpenPane(t.Context(), cfg, []string{"feature-branch"}, " demo;", true))
	var contents []byte
	require.Eventually(t, func() bool {
		var err error
		contents, err = os.ReadFile(agentMarker)
		return err == nil
	}, 5*time.Second, 50*time.Millisecond)
	require.Equal(t, "#{session_name},unset,unset,unset,preserved,session-editor,session-venv,unset,unset", string(contents))
	require.Contains(t, run("show-environment", "-g", "KWT_GITHUB_TOKEN"), "synthetic-global")
	require.Contains(t, run("show-environment", "-t", "fixture", "kwt_fleet_token"), "synthetic-session")
	require.Contains(t, run("show-environment", "-t", "fixture", "CuStOm_SeCrEt"), "synthetic-custom")
}

func TestOpenPaneFlagsReachAgent(t *testing.T) {
	f := newPaneFixture(t)
	run, caller := f.run, f.caller
	originalContext := openCmd.Context()
	openCmd.SetContext(t.Context())
	t.Cleanup(func() { openCmd.SetContext(originalContext) })
	paneFlag := openCmd.Flags().Lookup("pane")
	agentFlag := openCmd.Flags().Lookup("agent")
	require.NoError(t, paneFlag.Value.Set("true"))
	paneFlag.Changed = true
	require.NoError(t, agentFlag.Value.Set(" demo;"))
	agentFlag.Changed = true
	t.Cleanup(func() {
		_ = paneFlag.Value.Set("false")
		paneFlag.Changed = false
		_ = agentFlag.Value.Set("")
		agentFlag.Changed = false
	})
	cfg := &cli.CommandContext{Config: &models.Config{Agents: map[string]string{"demo;": "sleep 30;"}}}
	require.NoError(t, runOpenWithContext(openCmd, []string{"feature-branch"}, cfg))
	pane := strings.Split(run("list-panes", "-t", caller, "-F", "#{pane_id}"), "\n")[1]
	require.Equal(t, "demo;", run("display-message", "-p", "-t", pane, "#{@kwt_pane_agent}"))
}

func TestPaneAgentShell(t *testing.T) {
	for _, shell := range []string{"/bin/bash", "/opt/homebrew/bin/zsh", "/bin/ksh"} {
		got, err := paneAgentShell(shell, "agent")
		require.NoError(t, err)
		require.Equal(t, []string{shell, "-l", "-i", "-c", "agent"}, got)
	}
	for _, shell := range []string{"/bin/sh", "/tmp/custom-shell"} {
		got, err := paneAgentShell(shell, "agent")
		require.NoError(t, err)
		require.Equal(t, []string{shell, "-i", "-c", "agent"}, got)
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, shell := range []string{"/bin/csh", "/bin/tcsh"} {
		got, err := paneAgentShell(shell, "agent;")
		require.NoError(t, err)
		require.Equal(t, []string{executable, "session", "pane-shell", shell, "-i", "-c", "agent;"}, got)
	}
}

func TestOpenPaneRejectsInvalidAgentAndDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KWT_HOME", filepath.Join(home, "kwt"))
	t.Setenv("TMUX", "/tmp/dummy,1,0")
	t.Setenv("TMUX_PANE", "%1")
	workspace := models.Workspace{Name: "notes", Path: t.TempDir()}
	cfg := &cli.CommandContext{Config: &models.Config{Workspaces: []models.Workspace{workspace}, Agents: map[string]string{"blank": "  "}}}
	for agent, message := range map[string]string{"": "empty agent name", "missing": "--agent: unknown agent", "blank": "empty command"} {
		require.ErrorContains(t, runOpenPane(t.Context(), cfg, []string{"dummy"}, agent, true), message)
	}
	require.ErrorContains(t, runOpenPane(t.Context(), cfg, []string{workspace.Path}, "", false), "Git worktree")
	t.Setenv("TMUX_PANE", "invalid")
	require.ErrorContains(t, runOpenPane(t.Context(), cfg, nil, "", false), "requires running inside tmux")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "%1")
	require.ErrorContains(t, runOpenPane(t.Context(), cfg, nil, "", false), "requires running inside tmux")
}

func TestOpenAgentRequiresPane(t *testing.T) {
	t.Cleanup(func() { openPaneMode = false })
	openPaneMode = false
	cmd, _, _ := cmdtest.NewCommand()
	cmdtest.MarkFlagsChanged(t, cmd, "agent")
	require.ErrorContains(t, runOpenWithContext(cmd, nil, &cli.CommandContext{Config: &models.Config{}}), "--agent requires --pane")
}

func TestOpenPaneRejectsWorkspaceFlagsOnlyInPaneMode(t *testing.T) {
	pane := openCmd.Flags().Lookup("pane")
	layout := openCmd.Flags().Lookup("layout")
	t.Cleanup(func() {
		pane.Changed = false
		layout.Changed = false
	})
	// --pane=false is the default, so it leaves workspace flags available.
	pane.Changed = true
	layout.Changed = true
	require.NoError(t, openCmd.ValidateFlagGroups())

	t.Cleanup(func() { openPaneMode = false })
	openPaneMode = true
	cmd, _, _ := cmdtest.NewCommand()
	cmdtest.MarkFlagsChanged(t, cmd, "layout")
	require.ErrorContains(t, runOpenWithContext(cmd, nil, &cli.CommandContext{Config: &models.Config{}}), "--pane cannot be used with --layout")
}

func TestOpenPaneReportsAgentMarkFailure(t *testing.T) {
	f := newPaneFixture(t)
	tmuxPath, err := exec.LookPath("tmux")
	require.NoError(t, err)
	// Only marking the new pane fails, so restore would lose its agent.
	bin := t.TempDir()
	wrapper := "#!/bin/sh\ncase \" $* \" in *\" set-option -p \"*) echo synthetic-refusal >&2; exit 1;; esac\nexec '" + tmuxPath + "' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte(wrapper), 0o700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := &cli.CommandContext{Config: &models.Config{Agents: map[string]string{"demo": "sleep 30"}}}
	err = runOpenPane(t.Context(), cfg, []string{"feature-branch"}, "demo", true)
	var tmuxErr *tmuxrestore.CommandError
	require.ErrorAs(t, err, &tmuxErr)
	require.Equal(t, "set-option", tmuxErr.Args[0])
	require.ErrorContains(t, err, "synthetic-refusal")
	require.Len(t, strings.Split(f.run("list-panes", "-t", f.caller, "-F", "#{pane_id}"), "\n"), 2)
}

func TestFailedOpenPanePreservesReview(t *testing.T) {
	f := newPaneFixture(t)
	reg, err := registry.New()
	require.NoError(t, err)
	require.NoError(t, reg.Register(&registry.WorktreeEntry{Path: f.target, Branch: "main", Generation: f.generation, UnreviewedRemoteSource: true}))
	t.Setenv("TMUX_PANE", "%999999")
	require.Error(t, runOpenPane(t.Context(), &cli.CommandContext{Config: &models.Config{}}, []string{"feature-branch"}, "", false))
	reg, err = registry.New()
	require.NoError(t, err)
	require.True(t, reg.IsUnreviewedRemoteSource(f.target))
}
