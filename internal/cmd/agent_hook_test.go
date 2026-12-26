package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
)

func agentHookPreviewFixture(t *testing.T) (string, func(...string) string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, profile := range agenthook.Profiles() {
		if profile.ConfigEnvironment != "" {
			t.Setenv(profile.ConfigEnvironment, "")
		}
	}
	t.Setenv("KWT_HOME", filepath.Join(home, "kwt"))
	require.NoError(t, os.Mkdir(filepath.Join(home, ".claude"), 0o700))
	run := func(args ...string) string {
		t.Helper()
		t.Setenv("KWT_TEST_ARGS", strings.Join(append([]string{"agent-hook"}, args...), "\n"))
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKwtHelperProcess$")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		return string(output)
	}
	return home, run
}

func TestAgentHookDuplicateSelectionPreviewMatchesApply(t *testing.T) {
	for _, operation := range []string{"install", "uninstall"} {
		t.Run(operation, func(t *testing.T) {
			_, run := agentHookPreviewFixture(t)
			if operation == "uninstall" {
				run("install", "--agent", "claude")
			}
			preview := run(operation, "--dry-run", "--agent", "claude", "--agent", " CLAUDE ")
			apply := run(operation, "--agent", "claude", "--agent", " CLAUDE ")
			previewVerb, applyVerb := "Would install", "Installed"
			if operation == "uninstall" {
				previewVerb, applyVerb = "Would remove", "Removed"
			}
			assert.Equal(t, 1, strings.Count(apply, applyVerb), apply)
			assert.Equal(t, 1, strings.Count(preview, previewVerb), preview)
			if operation == "install" {
				assert.Contains(t, apply, "Already current:")
			}
		})
	}
}

func TestAgentHookDryRunJSONAndUninstall(t *testing.T) {
	home, run := agentHookPreviewFixture(t)
	path := filepath.Join(home, ".claude", "settings.json")
	var plan struct {
		DryRun bool `json:"dry_run"`
		Agents []struct {
			Agent      string `json:"agent"`
			ConfigPath string `json:"config_path"`
			Changed    bool   `json:"changed"`
		} `json:"agents"`
	}
	output := run("install", "--dry-run", "--agent", "claude", "--json")
	assert.NoDirExists(t, filepath.Join(home, "kwt"))
	require.NoError(t, json.NewDecoder(strings.NewReader(string(output))).Decode(&plan))
	require.True(t, plan.DryRun)
	require.Len(t, plan.Agents, 1)
	assert.Equal(t, "claude", plan.Agents[0].Agent)
	assert.Equal(t, path, plan.Agents[0].ConfigPath)
	assert.True(t, plan.Agents[0].Changed)
	assert.NoFileExists(t, path)
	run("install", "--agent", "claude")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	output = run("uninstall", "--dry-run", "--agent", "claude", "--json")
	require.NoError(t, json.NewDecoder(strings.NewReader(string(output))).Decode(&plan))
	require.Len(t, plan.Agents, 1)
	assert.True(t, plan.Agents[0].Changed)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	run("uninstall", "--agent", "claude")
	output = run("uninstall", "--dry-run", "--json")
	require.NoError(t, json.NewDecoder(strings.NewReader(string(output))).Decode(&plan))
	assert.NotNil(t, plan.Agents)
	assert.Empty(t, plan.Agents)
}

func TestAgentHookForeignEntryCLI(t *testing.T) {
	home, run := agentHookPreviewFixture(t)
	runAllowError := func(args ...string) (string, error) {
		t.Helper()
		t.Setenv("KWT_TEST_ARGS", strings.Join(append([]string{"agent-hook"}, args...), "\n"))
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKwtHelperProcess$")
		output, err := cmd.CombinedOutput()
		return string(output), err
	}

	path := filepath.Join(home, ".claude", "settings.json")
	foreignCmd := "kwt agent-hook run --agent claude --source kwt-tmux-agent-state"
	foreignJSON := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + foreignCmd + `","_managedBy":"skillshare:kwt"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(foreignJSON), 0o600))

	// Status shows the foreign hook as present, naming its owner, and not owned by kwt.
	statusOut := run("status")
	assert.Contains(t, statusOut, "Claude Code")
	assert.Contains(t, statusOut, "present, managed by skillshare (not owned by kwt)")
	assert.Contains(t, statusOut, "--replace")

	// Status JSON includes the foreign entry with installed=false and current=false.
	statusJSON := run("status", "--json")
	var statusPayload struct {
		Agents []struct {
			Agent     string `json:"agent"`
			Installed bool   `json:"installed"`
			Current   bool   `json:"current"`
			Foreign   []struct {
				Event     string `json:"event"`
				Command   string `json:"command"`
				ManagedBy string `json:"managed_by"`
			} `json:"foreign"`
		} `json:"agents"`
	}
	require.NoError(t, json.Unmarshal([]byte(statusJSON), &statusPayload))
	var foundClaude bool
	for _, agent := range statusPayload.Agents {
		if agent.Agent != "claude" {
			continue
		}
		foundClaude = true
		assert.False(t, agent.Installed)
		assert.False(t, agent.Current)
		require.Len(t, agent.Foreign, 1)
		assert.Equal(t, "Stop", agent.Foreign[0].Event)
		assert.Equal(t, foreignCmd, agent.Foreign[0].Command)
		assert.Equal(t, "skillshare", agent.Foreign[0].ManagedBy)
	}
	require.True(t, foundClaude)

	// Install without --replace exits non-zero, names skillshare, and leaves the file untouched.
	installOut, err := runAllowError("install", "--agent", "claude")
	require.Error(t, err)
	assert.Contains(t, installOut, "Skipped Claude Code hooks")
	assert.Contains(t, installOut, "managed by skillshare")
	assert.Contains(t, installOut, "--replace")
	afterInstall, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, foreignJSON, string(afterInstall))

	// Install --dry-run --json reports foreign hooks as clean JSON and exits non-zero.
	planOut, err := runAllowError("install", "--agent", "claude", "--dry-run", "--json")
	require.Error(t, err)
	var planPayload struct {
		DryRun bool `json:"dry_run"`
		Agents []struct {
			Agent   string `json:"agent"`
			Changed bool   `json:"changed"`
			Foreign []struct {
				ManagedBy string `json:"managed_by"`
			} `json:"foreign"`
		} `json:"agents"`
	}
	require.NoError(t, json.Unmarshal([]byte(planOut), &planPayload), planOut)
	require.True(t, planPayload.DryRun)
	require.Len(t, planPayload.Agents, 1)
	assert.False(t, planPayload.Agents[0].Changed)
	require.Len(t, planPayload.Agents[0].Foreign, 1)
	assert.Equal(t, "skillshare", planPayload.Agents[0].Foreign[0].ManagedBy)

	// Uninstall without --replace exits non-zero, names skillshare, and leaves the file untouched.
	uninstallOut, err := runAllowError("uninstall", "--agent", "claude")
	require.Error(t, err)
	assert.Contains(t, uninstallOut, "Kept 1 hook for Claude Code")
	assert.Contains(t, uninstallOut, "managed by skillshare")
	assert.Contains(t, uninstallOut, "--replace")
	afterUninstall, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, foreignJSON, string(afterUninstall))

	// Install --replace takes over the foreign hook.
	replaceOut := run("install", "--agent", "claude", "--replace")
	assert.Contains(t, replaceOut, "Installed Claude Code hooks")
	statusAfter := run("status")
	assert.Contains(t, statusAfter, "Claude Code          installed")

	// Uninstall --replace removes a foreign hook when explicitly asked.
	require.NoError(t, os.WriteFile(path, []byte(foreignJSON), 0o600))
	forceUninstallOut := run("uninstall", "--agent", "claude", "--replace")
	assert.Contains(t, forceUninstallOut, "Removed Claude Code hooks")
	afterForce, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(afterForce), "kwt-tmux-agent-state")

	// Targeted --agent claude --json still emits Claude's foreign-hook status
	// even if an unrelated agent's config contains malformed JSON.
	codexDir := filepath.Join(home, ".codex")
	require.NoError(t, os.MkdirAll(codexDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(codexDir, "hooks.json"), []byte("{not valid json"), 0o600))
	require.NoError(t, os.WriteFile(path, []byte(foreignJSON), 0o600))
	targetedJSON, err := runAllowError("install", "--agent", "claude", "--json")
	require.Error(t, err)
	var targetedPayload struct {
		Agents []struct {
			Agent   string `json:"agent"`
			Foreign []struct {
				ManagedBy string `json:"managed_by"`
			} `json:"foreign"`
		} `json:"agents"`
	}
	require.NoError(t, json.Unmarshal([]byte(targetedJSON), &targetedPayload), targetedJSON)
	require.Len(t, targetedPayload.Agents, 1)
	assert.Equal(t, "claude", targetedPayload.Agents[0].Agent)
	require.Len(t, targetedPayload.Agents[0].Foreign, 1)
	assert.Equal(t, "skillshare", targetedPayload.Agents[0].Foreign[0].ManagedBy)
}

// TestAgentHookRunHelperProcess is the kwt process the tests below start. It
// goes through Execute with the real arguments, as an agent's hook would.
func TestAgentHookRunHelperProcess(t *testing.T) {
	if os.Getenv("KWT_TEST_AGENT_HOOK_RUN") != "1" {
		t.Skip("helper process")
	}
	os.Args = []string{
		os.Args[0], "agent-hook", "run", "--agent", "claude", "--source", "kwt-tmux-agent-state",
	}
	Execute()
}

func TestAgentHookRunRecordsStateDespiteBrokenConfig(t *testing.T) {
	kwtHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(kwtHome, "config.toml"), []byte("invalid = [\n"), 0o600))

	state, _ := recordStopThroughHook(t, kwtHome, true)
	assert.Regexp(t, `^done [0-9]+ claude$`, state)
}

func TestAgentHookRunRecordsStateWhileConfigIsLocked(t *testing.T) {
	kwtHome := t.TempDir()
	lock := flock.New(filepath.Join(kwtHome, "config.toml.lock"))
	require.NoError(t, lock.Lock())
	t.Cleanup(func() { _ = lock.Unlock() })

	state, _ := recordStopThroughHook(t, kwtHome, true)
	assert.Regexp(t, `^done [0-9]+ claude$`, state)
}

func TestAgentHookRunRecordsNothingFromOutsideItsPane(t *testing.T) {
	// Codex's shared background server runs every session's hooks with the
	// tmux environment of the pane that started the server.
	state, resume := recordStopThroughHook(t, t.TempDir(), false)
	assert.Empty(t, state)
	assert.Empty(t, resume)
}

// recordStopThroughHook sends a Stop event through a kwt hook process whose
// tmux environment names a private pane, and returns the pane's recorded
// state and resume record. With inPane, the hook runs in that pane;
// otherwise it runs from the test. The hook must finish well within an
// agent's two-second hook timeout.
func recordStopThroughHook(t *testing.T, kwtHome string, inPane bool) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux pane options are POSIX-only")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not found in PATH")
	}
	socket := fmt.Sprintf("kwt-agenthook-%d-%d", os.Getpid(), time.Now().UnixNano())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, "tmux", "-L", socket, "kill-server").Run()
	})
	tmux := func(args ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), "tmux", append([]string{"-f", os.DevNull, "-L", socket}, args...)...)
	}
	created, err := tmux("new-session", "-d", "-P", "-F", "#{pane_id}\t#{socket_path},#{pid},0").CombinedOutput()
	require.NoError(t, err, string(created))
	fields := strings.Split(strings.TrimSpace(string(created)), "\t")
	require.Len(t, fields, 2)

	env := []string{"KWT_TEST_AGENT_HOOK_RUN=1", "KWT_HOME=" + kwtHome}
	payload := `{"session_id":"s-1","transcript_path":"/tmp/t.jsonl","cwd":"/tmp",` +
		`"permission_mode":"default","hook_event_name":"Stop"}`
	var elapsed time.Duration
	if inPane {
		elapsed = runInPane(t, tmux, fields[0], "TestAgentHookRunHelperProcess", env, payload)
	} else {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		hook := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAgentHookRunHelperProcess$")
		hook.Env = append(os.Environ(), append(env,
			"HOST_PROC=/proc", "TMUX="+fields[1], "TMUX_PANE="+fields[0])...)
		hook.Stdin = strings.NewReader(payload)
		started := time.Now()
		output, err := hook.CombinedOutput()
		require.NoError(t, err, string(output))
		elapsed = time.Since(started)
	}
	assert.Less(t, elapsed, 2*time.Second, "hook must not wait on kwt configuration") //nolint:kennlint // benchtest: the agent stops a hook after two seconds

	option := func(name string) string {
		value, err := tmux("show-options", "-p", "-q", "-v", "-t", fields[0], name).CombinedOutput()
		require.NoError(t, err, string(value))
		return strings.TrimSpace(string(value))
	}
	return option("@kwt_agent"), option("@kwt_agent_resume")
}

// runInPane runs the test binary's helper test in pane, below the pane's
// shell as a hook runs below an agent, and returns how long it took. The
// helper reads stdin and sees env on top of the pane's tmux environment.
// Afterwards the pane sleeps, which keeps its server running.
func runInPane(
	t *testing.T, tmux func(...string) *exec.Cmd, pane, helper string, env []string, stdin string,
) time.Duration {
	t.Helper()
	dir := t.TempDir()
	input := filepath.Join(dir, "input")
	output := filepath.Join(dir, "output")
	status := filepath.Join(dir, "status")
	require.NoError(t, os.WriteFile(input, []byte(stdin), 0o600))
	var script strings.Builder
	// kwt's test harness hides the process table on Linux; the hook reads it
	// to find its pane.
	for _, entry := range append(slices.Clone(env), "HOST_PROC=/proc") {
		name, value, _ := strings.Cut(entry, "=")
		fmt.Fprintf(&script, "export %s=%s\n", name, shellQuote(value))
	}
	// The commands after the helper keep the shell from exec'ing it.
	fmt.Fprintf(&script, "%s -test.run=%s <%s >%s 2>&1\necho $? >%s\nexec sleep 600\n",
		shellQuote(os.Args[0]), shellQuote("^"+helper+"$"),
		shellQuote(input), shellQuote(output), shellQuote(status))
	path := filepath.Join(dir, "run.sh")
	require.NoError(t, os.WriteFile(path, []byte(script.String()), 0o600))

	started := time.Now()
	respawned, err := tmux("respawn-pane", "-k", "-t", pane, "/bin/sh "+shellQuote(path)).CombinedOutput()
	require.NoError(t, err, string(respawned))
	require.Eventually(t, func() bool {
		code, err := os.ReadFile(status)
		return err == nil && len(code) > 0
	}, 20*time.Second, 10*time.Millisecond, "helper did not finish in its pane")
	elapsed := time.Since(started)
	code, err := os.ReadFile(status)
	require.NoError(t, err)
	logged, _ := os.ReadFile(output)
	require.Equal(t, "0", strings.TrimSpace(string(code)), string(logged))
	return elapsed
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
