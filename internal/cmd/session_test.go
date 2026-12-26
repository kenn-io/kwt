package cmd

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/internal/tmuxrestore"
)

// TestKwtHelperProcess runs kwt with the arguments in KWT_TEST_ARGS,
// separated by newlines, through Execute as a real invocation would.
func TestKwtHelperProcess(t *testing.T) {
	args := os.Getenv("KWT_TEST_ARGS")
	if args == "" {
		t.Skip("helper process")
	}
	os.Args = append([]string{os.Args[0]}, strings.Split(args, "\n")...)
	Execute()
	// Exit before the test framework prints its result to stdout.
	os.Exit(0)
}

func runKwt(t *testing.T, e cmdtest.SessionEnv, stdin string, extraEnv []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKwtHelperProcess$")
	cmd.Env = e.Environ(append(extraEnv, "KWT_TEST_ARGS="+strings.Join(args, "\n"))...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return stdout.String(), err
}

// runAgentHook runs an agent hook in pane on the default server, as an agent there
// would.
func runAgentHook(t *testing.T, e cmdtest.SessionEnv, agent, pane, payload string) time.Duration {
	t.Helper()
	args := []string{"agent-hook", "run", "--agent", agent, "--source", "kwt-tmux-agent-state"}
	tmux := func(args ...string) *exec.Cmd {
		return e.Tmux(t.Context(), append([]string{"-L", "default"}, args...)...)
	}
	return runInPane(t, tmux, pane, "TestKwtHelperProcess", []string{
		"KWT_HOME=" + e.Home, "TMUX_TMPDIR=" + e.Tmpdir, "KWT_TEST_ARGS=" + strings.Join(args, "\n"),
	}, payload)
}

func runSnapshot(t *testing.T, e cmdtest.SessionEnv) []tmuxrestore.Listed {
	t.Helper()
	output, err := runKwt(t, e, "", nil, "session", "snapshot", "--json")
	require.NoError(t, err, output)
	var listing struct {
		Entries []tmuxrestore.Listed `json:"entries"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &listing), output)
	return listing.Entries
}

func TestAgentHookRecordsTheConversationAndSaves(t *testing.T) {
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")

	elapsed := runAgentHook(t, env, "claude", pane, cmdtest.SessionStartPayload("c-1"))
	assert.Less(t, elapsed, 2*time.Second)

	value := env.MustTmux(t, "-L", "default", "show-options", "-p", "-q", "-v", "-t", pane, tmuxrestore.ResumeOption)
	record, err := tmuxrestore.DecodeRecord(value)
	require.NoError(t, err)
	assert.Equal(t, "c-1", record.ConversationID)
	assert.Equal(t, "plan", record.PermissionMode)

	files, err := filepath.Glob(filepath.Join(env.Home, "tmux", "*.json"))
	require.NoError(t, err)
	assert.Len(t, files, 1, "the hook saved the live snapshot")
}

func TestAgentHookRecordsOnlyAgentsRestoreCanResume(t *testing.T) {
	// Restore knows how to resume Claude Code, Codex, and agy. A record for
	// any other agent could not be replayed.
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	show := func() string {
		return strings.TrimSpace(env.MustTmux(t, "-L", "default", "show-options", "-p", "-q", "-v", "-t", pane, tmuxrestore.ResumeOption))
	}

	runAgentHook(t, env, "gemini", pane, cmdtest.SessionStartPayload("g-1"))
	assert.Empty(t, show())

	runAgentHook(t, env, "codex", pane, cmdtest.SessionStartPayload("x-1"))
	assert.Contains(t, show(), "x-1")

	runAgentHook(t, env, "agy", pane, `{"conversationId":"a-1","hookEventName":"Stop",`+
		`"transcriptPath":"/tmp/a-1/transcript_full.jsonl","fullyIdle":true}`)
	record, err := tmuxrestore.DecodeRecord(show())
	require.NoError(t, err)
	assert.Equal(t, "agy", record.Agent)
	assert.Equal(t, "a-1", record.ConversationID)
	assert.Equal(t, "/tmp/a-1/transcript_full.jsonl", record.TranscriptPath)
}

func TestAgentHookKeepsATurnAShutdownSignalEnded(t *testing.T) {
	// A shutdown can signal Claude Code before it stops tmux. The agent's
	// end hook clears the pane's activity, but the saved snapshot must still
	// show the turn it cut short, so a restore can continue it.
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	event := func(name, extra string) string {
		return `{"session_id":"c-1","transcript_path":"/tmp/c-1.jsonl","cwd":"/tmp",` +
			`"permission_mode":"default","hook_event_name":"` + name + `"` + extra + `}`
	}

	runAgentHook(t, env, "claude", pane, cmdtest.SessionStartPayload("c-1"))
	runAgentHook(t, env, "claude", pane, event("UserPromptSubmit", `,"prompt":"go on"`))
	runAgentHook(t, env, "claude", pane, event("SessionEnd", `,"reason":"other"`))
	assert.Empty(t, strings.TrimSpace(env.MustTmux(t, "-L", "default", "show-options", "-p", "-q", "-v", "-t", pane, "@kwt_agent")),
		"the live indicator is cleared")
	env.MustTmux(t, "-L", "default", "kill-server")

	entries := runSnapshot(t, env)
	require.Len(t, entries, 1)
	assert.Equal(t, []string{"claude"}, entries[0].Interrupted)
}

func TestAgentHookSavesIntoAFreshKwtHome(t *testing.T) {
	env := cmdtest.NewSessionEnv(t)
	env.Home = filepath.Join(env.Home, "not-yet")
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")

	runAgentHook(t, env, "claude", pane, cmdtest.SessionStartPayload("c-1"))

	files, err := filepath.Glob(filepath.Join(env.Home, "tmux", "*.json"))
	require.NoError(t, err)
	assert.Len(t, files, 1)
}

func TestSessionSnapshotWorksWithAFreshKwtHome(t *testing.T) {
	env := cmdtest.NewSessionEnv(t)
	env.Home = filepath.Join(env.Home, "not-yet")

	assert.Empty(t, runSnapshot(t, env))
}

func TestSessionSnapshotListsSessionsFromAStoppedServer(t *testing.T) {
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	runAgentHook(t, env, "codex", pane, cmdtest.SessionStartPayload("x-1"))
	assert.Empty(t, runSnapshot(t, env), "nothing is restorable while the server runs")

	env.MustTmux(t, "-L", "default", "kill-server")
	entries := runSnapshot(t, env)
	require.Len(t, entries, 1)
	assert.Equal(t, "work", entries[0].Session)
	assert.Equal(t, "default", entries[0].Socket.Name)
	assert.Equal(t, []string{"codex"}, entries[0].Agents)
	assert.False(t, entries[0].NameTaken)
}

func TestSessionSnapshotSurvivesAMissingTmuxTmpdir(t *testing.T) {
	// TMUX_TMPDIR can name a directory the reboot removed.
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	runAgentHook(t, env, "codex", pane, cmdtest.SessionStartPayload("x-1"))
	env.MustTmux(t, "-L", "default", "kill-server")
	env.Tmpdir = filepath.Join(env.Tmpdir, "gone")

	entries := runSnapshot(t, env)

	require.Len(t, entries, 1, "the saved server is still read")
	assert.Equal(t, "work", entries[0].Session)
}

func TestSessionDismissAndForget(t *testing.T) {
	env := cmdtest.NewSessionEnv(t)
	for _, name := range []string{"work", "ops"} {
		pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", name, "-P", "-F", "#{pane_id}")
		runAgentHook(t, env, "claude", pane, cmdtest.SessionStartPayload("c-"+name))
	}
	env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "scratch")
	identity := strings.Fields(env.MustTmux(t, "-L", "default", "display-message", "-p", "-t", "scratch",
		"#{socket_path} #{session_id} #{pid} #{session_created}"))
	require.Len(t, identity, 4)
	runSnapshot(t, env)

	_, err := runKwt(t, env, "", nil, "session", "forget", "--socket", identity[0],
		"--session-id", identity[1], "--server-pid", identity[2], "--created", identity[3])
	require.NoError(t, err)
	env.MustTmux(t, "-L", "default", "kill-server")
	entries := runSnapshot(t, env)
	require.Len(t, entries, 2, "a forgotten session is not restorable")
	assert.ElementsMatch(t, []string{"work", "ops"}, []string{entries[0].Session, entries[1].Session})

	_, err = runKwt(t, env, "", nil, "session", "dismiss", "nope")
	require.Error(t, err)
	_, err = runKwt(t, env, "", nil, "session", "dismiss", entries[0].ID)
	require.NoError(t, err)
	remaining := runSnapshot(t, env)
	require.Len(t, remaining, 1)
	assert.Equal(t, entries[1].ID, remaining[0].ID)

	_, err = runKwt(t, env, "", nil, "session", "dismiss", "--all")
	require.NoError(t, err)
	assert.Empty(t, runSnapshot(t, env))
}

func TestSessionForgetBySocketNameAfterTheServerStopped(t *testing.T) {
	// A front end that attaches with -L knows the socket's name, not its
	// path. Killing the server's last session stops the server, so tmux
	// cannot report the path any more.
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	runAgentHook(t, env, "claude", pane, cmdtest.SessionStartPayload("c-work"))
	identity := strings.Fields(env.MustTmux(t, "-L", "default", "display-message", "-p", "-t", "work",
		"#{session_id} #{pid} #{session_created}"))
	require.Len(t, identity, 3)
	env.MustTmux(t, "-L", "default", "kill-session", "-t", "work")

	_, err := runKwt(t, env, "", nil, "session", "forget", "--socket-name", "default",
		"--session-id", identity[0], "--server-pid", identity[1], "--created", identity[2])
	require.NoError(t, err)

	assert.Empty(t, runSnapshot(t, env), "a session killed on purpose is not restorable")
	_, err = runKwt(t, env, "", nil, "session", "forget", "--socket", "/tmp/s", "--socket-name", "default",
		"--session-id", identity[0], "--server-pid", identity[1], "--created", identity[2])
	assert.Error(t, err, "a path and a name cannot both name the socket")
}

func TestSessionExecRunsTheClaimedLaunchOnce(t *testing.T) {
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	fields := strings.Fields(env.MustTmux(t, "-L", "default", "display-message", "-p", "-t", pane, "#{socket_path} #{pid}"))
	require.Len(t, fields, 2)
	socket := tmuxrestore.Socket{Path: fields[0], Name: "default"}
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "ran")
	var id string
	store := tmuxrestore.OpenStore(env.Home)
	require.NoError(t, store.WithLock(t.Context(), socket, func(f *tmuxrestore.Files) error {
		f.Live = &tmuxrestore.Snapshot{Socket: socket, Server: tmuxrestore.ServerID{PID: "1"}, Sessions: []tmuxrestore.Session{{Name: "work"}}}
		f.Promote()
		entry := &f.Restorable.Entries[0]
		id = entry.ID
		entry.State, entry.LiveServer = tmuxrestore.StateLaunching, tmuxrestore.ServerID{PID: fields[1]}
		entry.Launches = []tmuxrestore.PaneLaunch{{
			PaneID: pane, Status: tmuxrestore.LaunchWaiting, Dir: dir,
			Argv: []string{"/bin/sh", "-c", "pwd -P > " + out},
		}}
		return nil
	}))
	tmuxEnv := []string{"TMUX=" + fields[0] + "," + fields[1] + ",0", "TMUX_PANE=" + pane}

	_, err := runKwt(t, env, "", tmuxEnv, "session", "exec", id, "0")
	require.NoError(t, err)
	ran, err := os.ReadFile(out)
	require.NoError(t, err)
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	assert.Equal(t, resolved, strings.TrimSpace(string(ran)), "the program runs in the saved directory")

	_, err = runKwt(t, env, "", tmuxEnv, "session", "exec", id, "0")
	assert.Error(t, err, "a launch runs once")
}

func TestSessionExecStartsNothingWhenItsDirectoryIsGone(t *testing.T) {
	env := cmdtest.NewSessionEnv(t)
	pane := env.MustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	fields := strings.Fields(env.MustTmux(t, "-L", "default", "display-message", "-p", "-t", pane, "#{socket_path} #{pid}"))
	require.Len(t, fields, 2)
	socket := tmuxrestore.Socket{Path: fields[0], Name: "default"}
	out := filepath.Join(t.TempDir(), "ran")
	var id string
	store := tmuxrestore.OpenStore(env.Home)
	require.NoError(t, store.WithLock(t.Context(), socket, func(f *tmuxrestore.Files) error {
		f.Live = &tmuxrestore.Snapshot{Socket: socket, Server: tmuxrestore.ServerID{PID: "1"}, Sessions: []tmuxrestore.Session{{Name: "work"}}}
		f.Promote()
		entry := &f.Restorable.Entries[0]
		id = entry.ID
		entry.State, entry.LiveServer = tmuxrestore.StateLaunching, tmuxrestore.ServerID{PID: fields[1]}
		entry.Launches = []tmuxrestore.PaneLaunch{{
			PaneID: pane, Status: tmuxrestore.LaunchWaiting, Dir: filepath.Join(t.TempDir(), "gone"),
			Argv: []string{"/bin/sh", "-c", "touch " + out},
		}}
		return nil
	}))

	_, err := runKwt(t, env, "", []string{"TMUX=" + fields[0] + "," + fields[1] + ",0", "TMUX_PANE=" + pane},
		"session", "exec", id, "0")

	require.Error(t, err)
	assert.NoFileExists(t, out, "the agent does not start in some other directory")
}
