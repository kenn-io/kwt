package agentstate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
)

func TestHookEventsRecordPaneState(t *testing.T) {
	pane := startPrivateTmuxPane(t)
	clock := time.Unix(1_800_000_000, 0)
	handler := Handler{
		Agent:    agenthook.AgentClaude,
		Recorder: NewTmuxRecorder(),
		Now:      func() time.Time { return clock },
	}

	// Each step runs one minute after the previous one, so the expected
	// stamp shows which event's time the pane keeps.
	steps := []struct {
		payload string
		want    string
	}{
		{claudePayload("UserPromptSubmit", `"prompt":"fix it"`), "working 1800000060 claude"},
		{claudePayload("PermissionRequest", `"tool_name":"Bash","tool_input":{"command":"ls"}`), "approval 1800000120 claude"},
		{claudePayload("PostToolUse", `"tool_name":"Bash","tool_input":{},"tool_response":{}`), "working 1800000180 claude"},
		{claudePayload("PreToolUse", `"tool_name":"AskUserQuestion","tool_input":{}`), "input 1800000240 claude"},
		{claudePayload("Notification", `"message":"Claude needs your permission","notification_type":"permission_prompt"`), "approval 1800000300 claude"},
		{claudePayload("Stop", ""), "done 1800000360 claude"},
		// Claude raises idle_prompt a minute after Stop. It must keep the
		// finished turn and its stamp, or a viewed turn would look new.
		{claudePayload("Notification", `"message":"waiting","notification_type":"idle_prompt"`), "done 1800000360 claude"},
		// A subagent finishing is not the session handing control back.
		{claudePayload("UserPromptSubmit", `"prompt":"again"`), "working 1800000480 claude"},
		{claudePayload("Stop", `"agent_id":"sub-1","agent_type":"Explore"`), "working 1800000480 claude"},
		{claudePayload("SessionEnd", `"reason":"prompt_input_exit"`), ""},
	}
	for _, step := range steps {
		clock = clock.Add(time.Minute)
		err := agenthook.Handle(
			t.Context(),
			agenthook.AgentClaude,
			strings.NewReader(step.payload),
			io.Discard,
			handler,
		)
		require.NoError(t, err, step.payload)
		assert.Equal(t, step.want, pane.option(t), step.payload)
	}
}

func TestRecorderOutsideTmuxDoesNothing(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	handler := Handler{
		Agent:    agenthook.AgentClaude,
		Recorder: NewTmuxRecorder(),
	}

	err := agenthook.Handle(
		t.Context(),
		agenthook.AgentClaude,
		strings.NewReader(claudePayload("Stop", "")),
		io.Discard,
		handler,
	)

	require.NoError(t, err)
}

func TestInstallTargetsAgentsPresentOnHost(t *testing.T) {
	home := isolateAgentConfig(t)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".claude"), 0o700))

	results, err := Install(Options{Executable: "/opt/kwt/bin/kwt"})
	require.NoError(t, err)

	require.Len(t, results, 1)
	assert.Equal(t, agenthook.AgentClaude, results[0].Agent)
	settings, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	require.NoError(t, err)
	assert.Contains(t, string(settings), "/opt/kwt/bin/kwt agent-hook run --agent claude "+Marker)

	statuses, err := Statuses("/opt/kwt/bin/kwt", false)
	require.NoError(t, err)
	claude := findStatus(t, statuses, agenthook.AgentClaude)
	assert.True(t, claude.Available)
	assert.True(t, claude.Installed)
	assert.True(t, claude.Current)
	codex := findStatus(t, statuses, agenthook.AgentCodex)
	assert.False(t, codex.Available)
	assert.False(t, codex.Installed)

	moved, err := Statuses("/opt/kwt-next/bin/kwt", false)
	require.NoError(t, err)
	claude = findStatus(t, moved, agenthook.AgentClaude)
	assert.True(t, claude.Installed)
	assert.False(t, claude.Current, "a moved executable needs reinstalling")

	removed, err := Uninstall(Options{Executable: "/opt/kwt/bin/kwt"})
	require.NoError(t, err)
	require.Len(t, removed, 1)
	statuses, err = Statuses("/opt/kwt/bin/kwt", false)
	require.NoError(t, err)
	assert.False(t, findStatus(t, statuses, agenthook.AgentClaude).Installed)
}

// A plain install keeps Codex hooks that run another kwt that still exists, so
// an app update that moves its kwt does not make Codex ask for trust again.
// An install that names the kwt to run moves them.
func TestExactInstallMovesHooksOffAnotherKwt(t *testing.T) {
	home := isolateAgentConfig(t)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".codex"), 0o700))
	pinned, err := os.Executable()
	require.NoError(t, err)
	stable := filepath.Join(t.TempDir(), "kwt")
	codex := []agenthook.Agent{agenthook.AgentCodex}
	_, err = Install(Options{Executable: pinned, Agents: codex})
	require.NoError(t, err)

	kept, err := Install(Options{Executable: stable, Agents: codex})
	require.NoError(t, err)
	assert.False(t, kept[0].Changed)
	statuses, err := Statuses(stable, true)
	require.NoError(t, err)
	assert.False(t, findStatus(t, statuses, agenthook.AgentCodex).Current, "the hooks still run the other kwt")

	moved, err := Install(Options{Executable: stable, Exact: true, Agents: codex})
	require.NoError(t, err)
	assert.True(t, moved[0].Changed)
	commands := codexHookCommands(t, filepath.Join(home, ".codex", "hooks.json"))
	require.NotEmpty(t, commands)
	for _, command := range commands {
		assert.Contains(t, command, stable)
		assert.NotContains(t, command, pinned)
	}
	statuses, err = Statuses(stable, true)
	require.NoError(t, err)
	assert.True(t, findStatus(t, statuses, agenthook.AgentCodex).Current)
}

// codexHookCommands reads every hook command from a Codex hooks file.
func codexHookCommands(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var config struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(data, &config))
	var commands []string
	for _, groups := range config.Hooks {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				commands = append(commands, hook.Command)
			}
		}
	}
	return commands
}

func TestInstallRejectsNamedAgentWithoutConfigDirectory(t *testing.T) {
	isolateAgentConfig(t)

	_, err := Install(Options{Executable: "/opt/kwt/bin/kwt", Agents: []agenthook.Agent{agenthook.AgentCodex}})

	require.ErrorContains(t, err, "Codex")
}

type tmuxPane struct {
	socket string
	id     string
}

func (p tmuxPane) option(t *testing.T) string {
	t.Helper()
	output, err := exec.CommandContext(
		t.Context(),
		"tmux", "-L", p.socket,
		"show-options", "-p", "-q", "-v", "-t", p.id, Option,
	).CombinedOutput()
	require.NoError(t, err, string(output))
	return strings.TrimSpace(string(output))
}

func startPrivateTmuxPane(t *testing.T) tmuxPane {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux pane options are POSIX-only")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not found in PATH")
	}
	socket := fmt.Sprintf("kwt-agentstate-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "tmux", "-L", socket, "kill-server").Run()
	})
	output, err := exec.CommandContext(
		t.Context(),
		"tmux", "-f", os.DevNull, "-L", socket,
		"new-session", "-d", "-P", "-F",
		"#{pane_id}\t#{socket_path},#{pid},#{session_id}",
	).CombinedOutput()
	require.NoError(t, err, string(output))
	fields := strings.Split(strings.TrimSpace(string(output)), "\t")
	require.Len(t, fields, 2)
	t.Setenv("TMUX", strings.Replace(fields[1], ",$", ",", 1))
	t.Setenv("TMUX_PANE", fields[0])
	return tmuxPane{socket: socket, id: fields[0]}
}

func claudePayload(event, fields string) string {
	payload := `{"session_id":"s-1","transcript_path":"/tmp/t.jsonl","cwd":"/tmp",` +
		`"permission_mode":"default","hook_event_name":"` + event + `"`
	if fields != "" {
		payload += "," + fields
	}
	return payload + "}"
}

func isolateAgentConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, profile := range agenthook.Profiles() {
		if profile.ConfigEnvironment != "" {
			t.Setenv(profile.ConfigEnvironment, "")
		}
	}
	return home
}

func findStatus(t *testing.T, statuses []Status, agent agenthook.Agent) Status {
	t.Helper()
	for _, status := range statuses {
		if status.Agent == agent {
			return status
		}
	}
	t.Fatalf("no status for %s", agent)
	return Status{}
}

func TestInstallUninstallDryRun(t *testing.T) {
	home := isolateAgentConfig(t)
	for _, dir := range []string{".claude", ".codex"} {
		require.NoError(t, os.Mkdir(filepath.Join(home, dir), 0o700))
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	preview, err := Install(Options{Executable: executable, DryRun: true})
	require.NoError(t, err)
	require.Len(t, preview, 2)
	for _, result := range preview {
		assert.True(t, result.Changed)
		assert.NoFileExists(t, result.ConfigPath)
	}
	_, err = Install(Options{Executable: executable})
	require.NoError(t, err)
	preview, err = Install(Options{Executable: executable, DryRun: true})
	require.NoError(t, err)
	for _, result := range preview {
		assert.False(t, result.Changed)
	}
	codex := []agenthook.Agent{agenthook.AgentCodex}
	moved := filepath.Join(t.TempDir(), "kwt")
	kept, err := Install(Options{Executable: moved, Agents: codex, DryRun: true})
	require.NoError(t, err)
	assert.False(t, kept[0].Changed)
	changed, err := Install(Options{Executable: moved, Exact: true, Agents: codex, DryRun: true})
	require.NoError(t, err)
	assert.True(t, changed[0].Changed)

	path := filepath.Join(home, ".claude", "settings.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	hooks := settings["hooks"].(map[string]any)
	hooks["Stop"] = append(hooks["Stop"].([]any), map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "other-tool"}}})
	data, err = json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	claude := []agenthook.Agent{agenthook.AgentClaude}
	removed, err := Uninstall(Options{Executable: executable, Agents: claude, DryRun: true})
	require.NoError(t, err)
	require.Len(t, removed, 1)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, data, after)
	_, err = Uninstall(Options{Executable: executable, Agents: claude})
	require.NoError(t, err)
	after, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(after), "other-tool")
	assert.NotContains(t, string(after), Marker)
}

func TestForeignHookLeftAloneUntilReplaced(t *testing.T) {
	home := isolateAgentConfig(t)
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")
	require.NoError(t, os.MkdirAll(claudeDir, 0o700))
	require.NoError(t, os.MkdirAll(codexDir, 0o700))

	foreignCmd := "kwt agent-hook run --agent claude " + Marker
	settingsPath := filepath.Join(claudeDir, "settings.json")
	foreignJSON := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + foreignCmd + `","_managedBy":"skillshare:kwt"}]}]}}`
	require.NoError(t, os.WriteFile(settingsPath, []byte(foreignJSON), 0o600))

	// Install skips Claude (leaving the foreign entry untouched), reports its
	// manager, and still installs Codex.
	results, err := Install(Options{Executable: "/opt/kwt/bin/kwt"})
	require.ErrorIs(t, err, agenthook.ErrForeignHook)
	require.Len(t, results, 2)
	var claudeRes, codexRes agenthook.Result
	for _, res := range results {
		switch res.Agent {
		case agenthook.AgentClaude:
			claudeRes = res
		case agenthook.AgentCodex:
			codexRes = res
		}
	}
	assert.False(t, claudeRes.Changed)
	require.Len(t, claudeRes.Foreign, 1)
	assert.Equal(t, "Stop", claudeRes.Foreign[0].Event)
	assert.Equal(t, foreignCmd, claudeRes.Foreign[0].Command)
	assert.Equal(t, "skillshare", claudeRes.Foreign[0].ManagedBy)
	assert.True(t, codexRes.Changed)

	afterInstall, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Equal(t, foreignJSON, string(afterInstall))

	// Statuses reports Claude's foreign entry as present but not owned without failing.
	statuses, err := Statuses("/opt/kwt/bin/kwt", false)
	require.NoError(t, err)
	claudeStatus := findStatus(t, statuses, agenthook.AgentClaude)
	assert.True(t, claudeStatus.Available)
	assert.False(t, claudeStatus.Installed)
	assert.False(t, claudeStatus.Current)
	require.Len(t, claudeStatus.Foreign, 1)
	assert.Equal(t, "skillshare", claudeStatus.Foreign[0].ManagedBy)
	assert.True(t, findStatus(t, statuses, agenthook.AgentCodex).Current)

	// Uninstall leaves Claude's foreign hook untouched and removes Codex's owned hooks.
	uninstalled, err := Uninstall(Options{Executable: "/opt/kwt/bin/kwt"})
	require.ErrorIs(t, err, agenthook.ErrForeignHook)
	require.Len(t, uninstalled, 2)
	afterUninstall, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Equal(t, foreignJSON, string(afterUninstall))

	// Install with ReplaceForeign takes over Claude's foreign hook cleanly.
	replaced, err := Install(Options{
		Executable:     "/opt/kwt/bin/kwt",
		Agents:         []agenthook.Agent{agenthook.AgentClaude},
		ReplaceForeign: true,
	})
	require.NoError(t, err)
	require.Len(t, replaced, 1)
	assert.True(t, replaced[0].Changed)
	assert.Empty(t, replaced[0].Foreign)

	statuses, err = Statuses("/opt/kwt/bin/kwt", false)
	require.NoError(t, err)
	claudeStatus = findStatus(t, statuses, agenthook.AgentClaude)
	assert.True(t, claudeStatus.Installed)
	assert.True(t, claudeStatus.Current)
	assert.Empty(t, claudeStatus.Foreign)

	// Uninstall with ReplaceForeign removes a foreign hook when explicitly asked.
	require.NoError(t, os.WriteFile(settingsPath, []byte(foreignJSON), 0o600))
	removed, err := Uninstall(Options{
		Executable:     "/opt/kwt/bin/kwt",
		Agents:         []agenthook.Agent{agenthook.AgentClaude},
		ReplaceForeign: true,
	})
	require.NoError(t, err)
	require.Len(t, removed, 1)
	assert.True(t, removed[0].Changed)
	afterForceUninstall, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.NotContains(t, string(afterForceUninstall), Marker)
}

func TestUninstallRemovesOwnedHooksWhileKeepingForeignEntry(t *testing.T) {
	home := isolateAgentConfig(t)
	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o700))

	_, err := Install(Options{
		Executable: "/opt/kwt/bin/kwt",
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
	})
	require.NoError(t, err)

	// Add a foreign marker entry alongside kwt's owned hooks.
	settingsPath := filepath.Join(claudeDir, "settings.json")
	data, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	var settings map[string]any
	require.NoError(t, json.Unmarshal(data, &settings))
	hooks := settings["hooks"].(map[string]any)
	foreignCmd := "custom-wrapper agent-hook run --agent claude " + Marker
	hooks["Stop"] = append(hooks["Stop"].([]any), map[string]any{
		"hooks": []any{map[string]any{
			"type":       "command",
			"command":    foreignCmd,
			"_managedBy": "dotfiles",
		}},
	})
	mixed, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(settingsPath, mixed, 0o600))

	// Status reports both kwt-owned installation and the foreign entry (not current).
	statuses, err := Statuses("/opt/kwt/bin/kwt", false)
	require.NoError(t, err)
	claudeStatus := findStatus(t, statuses, agenthook.AgentClaude)
	assert.True(t, claudeStatus.Installed)
	assert.False(t, claudeStatus.Current)
	require.Len(t, claudeStatus.Foreign, 1)
	assert.Equal(t, "dotfiles", claudeStatus.Foreign[0].ManagedBy)

	// Uninstall removes kwt's owned hooks while preserving the foreign entry.
	removed, err := Uninstall(Options{
		Executable: "/opt/kwt/bin/kwt",
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
	})
	require.ErrorIs(t, err, agenthook.ErrForeignHook)
	require.Len(t, removed, 1)
	assert.True(t, removed[0].Changed)
	require.Len(t, removed[0].Foreign, 1)
	assert.Equal(t, "dotfiles", removed[0].Foreign[0].ManagedBy)

	after, err := os.ReadFile(settingsPath)
	require.NoError(t, err)
	assert.Contains(t, string(after), foreignCmd)
	assert.NotContains(t, string(after), "/opt/kwt/bin/kwt")
}

func TestPreSidecarHooksAdoptCleanlyWithoutReplace(t *testing.T) {
	home := isolateAgentConfig(t)
	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o700))

	// PlanInstall generates the exact pre-sidecar config without writing a sidecar.
	planned, err := Install(Options{
		Executable: "/opt/kwt/bin/kwt",
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
		DryRun:     true,
	})
	require.NoError(t, err)
	require.Len(t, planned, 1)
	require.NoError(t, os.WriteFile(planned[0].ConfigPath, planned[0].Data, 0o600))
	assert.NoFileExists(t, filepath.Join(claudeDir, ".settings.json.agenthook"))

	statuses, err := Statuses("/opt/kwt/bin/kwt", false)
	require.NoError(t, err)
	claudeStatus := findStatus(t, statuses, agenthook.AgentClaude)
	assert.True(t, claudeStatus.Installed)
	assert.True(t, claudeStatus.Current)
	assert.Empty(t, claudeStatus.Foreign)

	removed, err := Uninstall(Options{
		Executable: "/opt/kwt/bin/kwt",
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
	})
	require.NoError(t, err)
	require.Len(t, removed, 1)
	assert.True(t, removed[0].Changed)
}

func TestUnlabeledForeignAndPreSidecarMovedExecutableRequireReplace(t *testing.T) {
	home := isolateAgentConfig(t)
	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o700))

	// Unlabeled hand-written entry containing Marker (no _managedBy or comment).
	settingsPath := filepath.Join(claudeDir, "settings.json")
	unlabeledCmd := "custom-kwt agent-hook run --agent claude " + Marker
	unlabeledJSON := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + unlabeledCmd + `"}]}]}}`
	require.NoError(t, os.WriteFile(settingsPath, []byte(unlabeledJSON), 0o600))

	res, err := Install(Options{
		Executable: "/opt/kwt/bin/kwt",
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
	})
	require.ErrorIs(t, err, agenthook.ErrForeignHook)
	require.Len(t, res, 1)
	require.Len(t, res[0].Foreign, 1)
	assert.Empty(t, res[0].Foreign[0].ManagedBy)

	statuses, err := StatusesFor("/opt/kwt/bin/kwt", false, []agenthook.Agent{agenthook.AgentClaude})
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	assert.False(t, statuses[0].Installed)
	require.Len(t, statuses[0].Foreign, 1)
	assert.Empty(t, statuses[0].Foreign[0].ManagedBy)

	// Pre-sidecar config pointing at a moved kwt path requires --replace once.
	require.NoError(t, os.Remove(settingsPath))
	planned, err := Install(Options{
		Executable: "/old/kwt/bin/kwt",
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
		DryRun:     true,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(settingsPath, planned[0].Data, 0o600))
	assert.NoFileExists(t, filepath.Join(claudeDir, ".settings.json.agenthook"))

	_, err = Install(Options{
		Executable: "/new/kwt/bin/kwt",
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
	})
	require.ErrorIs(t, err, agenthook.ErrForeignHook)

	statuses, err = StatusesFor("/new/kwt/bin/kwt", false, []agenthook.Agent{agenthook.AgentClaude})
	require.NoError(t, err)
	assert.False(t, statuses[0].Installed)
	assert.NotEmpty(t, statuses[0].Foreign)

	_, err = Install(Options{
		Executable:     "/new/kwt/bin/kwt",
		Agents:         []agenthook.Agent{agenthook.AgentClaude},
		ReplaceForeign: true,
	})
	require.NoError(t, err)
	statuses, err = StatusesFor("/new/kwt/bin/kwt", false, []agenthook.Agent{agenthook.AgentClaude})
	require.NoError(t, err)
	assert.True(t, statuses[0].Installed)
	assert.True(t, statuses[0].Current)
	assert.Empty(t, statuses[0].Foreign)
}

func TestConcurrentInstallsSerializeConfigAndSidecar(t *testing.T) {
	home := isolateAgentConfig(t)
	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o700))

	executables := []string{
		"/opt/kwt-a/bin/kwt",
		"/opt/kwt-b/bin/kwt",
		"/opt/kwt-c/bin/kwt",
		"/opt/kwt-d/bin/kwt",
	}
	var wg sync.WaitGroup
	errs := make([]error, len(executables))
	for i, exe := range executables {
		wg.Add(1)
		go func(idx int, path string) {
			defer wg.Done()
			_, errs[idx] = Install(Options{
				Executable: path,
				Exact:      true,
				Agents:     []agenthook.Agent{agenthook.AgentClaude},
			})
		}(i, exe)
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	// Config and ownership sidecar must agree with zero spurious foreign hooks.
	statuses, err := StatusesFor(executables[0], false, []agenthook.Agent{agenthook.AgentClaude})
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	assert.True(t, statuses[0].Installed)
	assert.Empty(t, statuses[0].Foreign)
}

func TestInstallLockSubprocessHelper(t *testing.T) {
	if os.Getenv("KWT_TEST_AGENTSTATE_LOCK_HELPER") != "1" {
		t.Skip("helper process")
	}
	_, err := Install(Options{
		Executable: os.Getenv("KWT_TEST_LOCK_EXE"),
		Exact:      true,
		Agents:     []agenthook.Agent{agenthook.AgentClaude},
	})
	require.NoError(t, err)
}

func TestConcurrentInstallsWaitAcrossDifferentTempDirs(t *testing.T) {
	home := isolateAgentConfig(t)
	claudeDir := filepath.Join(home, ".claude")
	require.NoError(t, os.MkdirAll(claudeDir, 0o700))

	tmpA, tmpB := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmpA)
	t.Setenv("TEMP", tmpA)
	t.Setenv("TMP", tmpA)

	unlock, err := lockAgentConfig(agenthook.AgentClaude)
	require.NoError(t, err)
	unlocked := false
	t.Cleanup(func() {
		if !unlocked {
			unlock()
		}
	})

	exe := "/opt/kwt-cross-tmp/bin/kwt"
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInstallLockSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		"KWT_TEST_AGENTSTATE_LOCK_HELPER=1",
		"KWT_TEST_LOCK_EXE="+exe,
		"TMPDIR="+tmpB,
		"TEMP="+tmpB,
		"TMP="+tmpB,
	)
	require.NoError(t, cmd.Start())

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	// While the parent holds the canonical config lock, the subprocess using a
	// completely different temp directory must wait and must not write settings.
	select {
	case err := <-done:
		t.Fatalf("subprocess finished before parent released config lock (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	assert.NoFileExists(t, filepath.Join(claudeDir, "settings.json"))

	unlock()
	unlocked = true

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("subprocess did not finish after parent released config lock")
	}

	statuses, err := StatusesFor(exe, false, []agenthook.Agent{agenthook.AgentClaude})
	require.NoError(t, err)
	require.Len(t, statuses, 1)
	assert.True(t, statuses[0].Installed)
	assert.True(t, statuses[0].Current)
	assert.Empty(t, statuses[0].Foreign)
}
