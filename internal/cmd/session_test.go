package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kwttmux "go.kenn.io/kwt/internal/tmux"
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

// sessionEnv isolates kwt home and tmux's socket directory. The socket
// directory is short because Unix socket paths are limited to about 100
// bytes.
type sessionEnv struct {
	home   string
	tmpdir string
}

func newSessionEnv(t *testing.T) sessionEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tmux is POSIX-only")
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not found in PATH")
	}
	tmpdir, err := os.MkdirTemp("/tmp", "kws")
	require.NoError(t, err)
	env := sessionEnv{home: t.TempDir(), tmpdir: tmpdir}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		for _, name := range []string{"default", "kwt", "other"} {
			_ = env.tmux(ctx, "-L", name, "kill-server").Run()
		}
		_ = os.RemoveAll(tmpdir)
	})
	return env
}

func (e sessionEnv) environ(extra ...string) []string {
	env := append(os.Environ(), "KWT_HOME="+e.home, "TMUX_TMPDIR="+e.tmpdir)
	return append(env, extra...)
}

func (e sessionEnv) tmux(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "tmux", append([]string{"-f", os.DevNull}, args...)...)
	cmd.Env = e.environ()
	return cmd
}

func (e sessionEnv) mustTmux(t *testing.T, args ...string) string {
	t.Helper()
	output, err := e.tmux(t.Context(), args...).CombinedOutput()
	require.NoError(t, err, string(output))
	return strings.TrimSpace(string(output))
}

func (e sessionEnv) kwt(t *testing.T, stdin string, extraEnv []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKwtHelperProcess$")
	cmd.Env = e.environ(append(extraEnv, "KWT_TEST_ARGS="+strings.Join(args, "\n"))...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return stdout.String(), err
}

// hook runs an agent hook in pane on the default server, as an agent there
// would.
func (e sessionEnv) hook(t *testing.T, agent, pane, payload string) time.Duration {
	t.Helper()
	args := []string{"agent-hook", "run", "--agent", agent, "--source", "kwt-tmux-agent-state"}
	tmux := func(args ...string) *exec.Cmd {
		return e.tmux(t.Context(), append([]string{"-L", "default"}, args...)...)
	}
	return runInPane(t, tmux, pane, "TestKwtHelperProcess", []string{
		"KWT_HOME=" + e.home, "TMUX_TMPDIR=" + e.tmpdir, "KWT_TEST_ARGS=" + strings.Join(args, "\n"),
	}, payload)
}

func sessionStartPayload(conversation string) string {
	return `{"session_id":"` + conversation + `","transcript_path":"/tmp/` + conversation +
		`.jsonl","cwd":"/tmp","permission_mode":"plan","hook_event_name":"SessionStart","source":"startup"}`
}

func (e sessionEnv) snapshot(t *testing.T) []tmuxrestore.Listed {
	t.Helper()
	output, err := e.kwt(t, "", nil, "session", "snapshot", "--json")
	require.NoError(t, err, output)
	var listing struct {
		Entries []tmuxrestore.Listed `json:"entries"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &listing), output)
	return listing.Entries
}

func TestAgentHookRecordsTheConversationAndSaves(t *testing.T) {
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")

	elapsed := env.hook(t, "claude", pane, sessionStartPayload("c-1"))
	assert.Less(t, elapsed, 2*time.Second)

	value := env.mustTmux(t, "-L", "default", "show-options", "-p", "-q", "-v", "-t", pane, tmuxrestore.ResumeOption)
	record, err := tmuxrestore.DecodeRecord(value)
	require.NoError(t, err)
	assert.Equal(t, "c-1", record.ConversationID)
	assert.Equal(t, "plan", record.PermissionMode)

	files, err := filepath.Glob(filepath.Join(env.home, "tmux", "*.json"))
	require.NoError(t, err)
	assert.Len(t, files, 1, "the hook saved the live snapshot")
}

func TestAgentHookRecordsOnlyAgentsRestoreCanResume(t *testing.T) {
	// Restore knows how to resume Claude Code, Codex, and agy. A record for
	// any other agent could not be replayed.
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	show := func() string {
		return strings.TrimSpace(env.mustTmux(t, "-L", "default", "show-options", "-p", "-q", "-v", "-t", pane, tmuxrestore.ResumeOption))
	}

	env.hook(t, "gemini", pane, sessionStartPayload("g-1"))
	assert.Empty(t, show())

	env.hook(t, "codex", pane, sessionStartPayload("x-1"))
	assert.Contains(t, show(), "x-1")

	env.hook(t, "agy", pane, `{"conversationId":"a-1","hookEventName":"Stop",`+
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
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	event := func(name, extra string) string {
		return `{"session_id":"c-1","transcript_path":"/tmp/c-1.jsonl","cwd":"/tmp",` +
			`"permission_mode":"default","hook_event_name":"` + name + `"` + extra + `}`
	}

	env.hook(t, "claude", pane, sessionStartPayload("c-1"))
	env.hook(t, "claude", pane, event("UserPromptSubmit", `,"prompt":"go on"`))
	env.hook(t, "claude", pane, event("SessionEnd", `,"reason":"other"`))
	assert.Empty(t, strings.TrimSpace(env.mustTmux(t, "-L", "default", "show-options", "-p", "-q", "-v", "-t", pane, "@kwt_agent")),
		"the live indicator is cleared")
	env.mustTmux(t, "-L", "default", "kill-server")

	entries := env.snapshot(t)
	require.Len(t, entries, 1)
	assert.Equal(t, []string{"claude"}, entries[0].Interrupted)
}

func TestAgentHookSavesIntoAFreshKwtHome(t *testing.T) {
	env := newSessionEnv(t)
	env.home = filepath.Join(env.home, "not-yet")
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")

	env.hook(t, "claude", pane, sessionStartPayload("c-1"))

	files, err := filepath.Glob(filepath.Join(env.home, "tmux", "*.json"))
	require.NoError(t, err)
	assert.Len(t, files, 1)
}

func TestSessionSnapshotWorksWithAFreshKwtHome(t *testing.T) {
	env := newSessionEnv(t)
	env.home = filepath.Join(env.home, "not-yet")

	assert.Empty(t, env.snapshot(t))
}

func TestSessionSnapshotListsSessionsFromAStoppedServer(t *testing.T) {
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	env.hook(t, "codex", pane, sessionStartPayload("x-1"))
	assert.Empty(t, env.snapshot(t), "nothing is restorable while the server runs")

	env.mustTmux(t, "-L", "default", "kill-server")
	entries := env.snapshot(t)
	require.Len(t, entries, 1)
	assert.Equal(t, "work", entries[0].Session)
	assert.Equal(t, "default", entries[0].Socket.Name)
	assert.Equal(t, []string{"codex"}, entries[0].Agents)
	assert.False(t, entries[0].NameTaken)
}

func TestSessionSnapshotSurvivesAMissingTmuxTmpdir(t *testing.T) {
	// TMUX_TMPDIR can name a directory the reboot removed.
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	env.hook(t, "codex", pane, sessionStartPayload("x-1"))
	env.mustTmux(t, "-L", "default", "kill-server")
	env.tmpdir = filepath.Join(env.tmpdir, "gone")

	entries := env.snapshot(t)

	require.Len(t, entries, 1, "the saved server is still read")
	assert.Equal(t, "work", entries[0].Session)
}

func TestSessionDismissAndForget(t *testing.T) {
	env := newSessionEnv(t)
	for _, name := range []string{"work", "ops"} {
		pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", name, "-P", "-F", "#{pane_id}")
		env.hook(t, "claude", pane, sessionStartPayload("c-"+name))
	}
	env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "scratch")
	identity := strings.Fields(env.mustTmux(t, "-L", "default", "display-message", "-p", "-t", "scratch",
		"#{socket_path} #{session_id} #{pid} #{session_created}"))
	require.Len(t, identity, 4)
	env.snapshot(t)

	_, err := env.kwt(t, "", nil, "session", "forget", "--socket", identity[0],
		"--session-id", identity[1], "--server-pid", identity[2], "--created", identity[3])
	require.NoError(t, err)
	env.mustTmux(t, "-L", "default", "kill-server")
	entries := env.snapshot(t)
	require.Len(t, entries, 2, "a forgotten session is not restorable")
	assert.ElementsMatch(t, []string{"work", "ops"}, []string{entries[0].Session, entries[1].Session})

	_, err = env.kwt(t, "", nil, "session", "dismiss", "nope")
	require.Error(t, err)
	_, err = env.kwt(t, "", nil, "session", "dismiss", entries[0].ID)
	require.NoError(t, err)
	remaining := env.snapshot(t)
	require.Len(t, remaining, 1)
	assert.Equal(t, entries[1].ID, remaining[0].ID)

	_, err = env.kwt(t, "", nil, "session", "dismiss", "--all")
	require.NoError(t, err)
	assert.Empty(t, env.snapshot(t))
}

func TestSessionForgetBySocketNameAfterTheServerStopped(t *testing.T) {
	// A front end that attaches with -L knows the socket's name, not its
	// path. Killing the server's last session stops the server, so tmux
	// cannot report the path any more.
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	env.hook(t, "claude", pane, sessionStartPayload("c-work"))
	identity := strings.Fields(env.mustTmux(t, "-L", "default", "display-message", "-p", "-t", "work",
		"#{session_id} #{pid} #{session_created}"))
	require.Len(t, identity, 3)
	env.mustTmux(t, "-L", "default", "kill-session", "-t", "work")

	_, err := env.kwt(t, "", nil, "session", "forget", "--socket-name", "default",
		"--session-id", identity[0], "--server-pid", identity[1], "--created", identity[2])
	require.NoError(t, err)

	assert.Empty(t, env.snapshot(t), "a session killed on purpose is not restorable")
	_, err = env.kwt(t, "", nil, "session", "forget", "--socket", "/tmp/s", "--socket-name", "default",
		"--session-id", identity[0], "--server-pid", identity[1], "--created", identity[2])
	assert.Error(t, err, "a path and a name cannot both name the socket")
}

func TestKillingASessionForgetsItOnlyWhenTheKillSucceeds(t *testing.T) {
	for name, killErr := range map[string]error{"killed": nil, "kill failed": errors.New("tmux failed")} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("KWT_HOME", t.TempDir())
			store, err := sessionStore()
			require.NoError(t, err)
			socket, err := namedSessionSocket("kwt")
			require.NoError(t, err)
			require.NoError(t, store.WithLock(t.Context(), socket, func(f *tmuxrestore.Files) error {
				f.Live = &tmuxrestore.Snapshot{
					Socket: socket, Server: tmuxrestore.ServerID{PID: "7"},
					Sessions: []tmuxrestore.Session{{ID: "$1", Created: "100"}, {ID: "$2", Created: "100"}},
				}
				return nil
			}))

			err = killAndForgetSession(t.Context(), "kwt",
				func() (kwttmux.SessionInstance, error) {
					return kwttmux.SessionInstance{ServerPID: "7", SessionID: "$1", Created: "100"}, nil
				},
				func() error {
					// The kill can end kwt too, so the session must be gone from disk by now.
					saved, err := os.ReadFile(filepath.Join(store.Dir, socket.Key()+".json"))
					require.NoError(t, err)
					assert.NotContains(t, string(saved), `"$1"`)
					return killErr
				},
				func(err error) { assert.NoError(t, err) },
			)

			require.ErrorIs(t, err, killErr)
			want := []string{"$2"}
			if killErr != nil {
				want = []string{"$1", "$2"}
			}
			var saved []string
			require.NoError(t, store.WithLock(t.Context(), socket, func(f *tmuxrestore.Files) error {
				for _, session := range f.Live.Sessions {
					saved = append(saved, session.ID)
				}
				return nil
			}))
			assert.Equal(t, want, saved)
		})
	}
}

func TestCancelingAKillLeavesTheSessionRunning(t *testing.T) {
	t.Setenv("KWT_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())

	err := killAndForgetSession(ctx, "kwt",
		func() (kwttmux.SessionInstance, error) {
			// Ctrl+C while another kwt command holds the saved state.
			cancel()
			return kwttmux.SessionInstance{ServerPID: "7", SessionID: "$1", Created: "100"}, nil
		},
		func() error { t.Error("killed after the cancellation"); return nil },
		func(err error) { assert.NoError(t, err) },
	)

	assert.ErrorIs(t, err, context.Canceled)
}

func TestSessionExecRunsTheClaimedLaunchOnce(t *testing.T) {
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	fields := strings.Fields(env.mustTmux(t, "-L", "default", "display-message", "-p", "-t", pane, "#{socket_path} #{pid}"))
	require.Len(t, fields, 2)
	socket := tmuxrestore.Socket{Path: fields[0], Name: "default"}
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "ran")
	var id string
	store := tmuxrestore.OpenStore(env.home)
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

	_, err := env.kwt(t, "", tmuxEnv, "session", "exec", id, "0")
	require.NoError(t, err)
	ran, err := os.ReadFile(out)
	require.NoError(t, err)
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	assert.Equal(t, resolved, strings.TrimSpace(string(ran)), "the program runs in the saved directory")

	_, err = env.kwt(t, "", tmuxEnv, "session", "exec", id, "0")
	assert.Error(t, err, "a launch runs once")
}

func TestSessionExecStartsNothingWhenItsDirectoryIsGone(t *testing.T) {
	env := newSessionEnv(t)
	pane := env.mustTmux(t, "-L", "default", "new-session", "-d", "-s", "work", "-P", "-F", "#{pane_id}")
	fields := strings.Fields(env.mustTmux(t, "-L", "default", "display-message", "-p", "-t", pane, "#{socket_path} #{pid}"))
	require.Len(t, fields, 2)
	socket := tmuxrestore.Socket{Path: fields[0], Name: "default"}
	out := filepath.Join(t.TempDir(), "ran")
	var id string
	store := tmuxrestore.OpenStore(env.home)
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

	_, err := env.kwt(t, "", []string{"TMUX=" + fields[0] + "," + fields[1] + ",0", "TMUX_PANE=" + pane},
		"session", "exec", id, "0")

	require.Error(t, err)
	assert.NoFileExists(t, out, "the agent does not start in some other directory")
}

func TestRestoreReportTextSaysWhatHappenedInEachPane(t *testing.T) {
	cmd := &cobra.Command{}
	var out bytes.Buffer
	cmd.SetOut(&out)

	require.NoError(t, printRestoreReports(cmd, []tmuxrestore.EntryReport{
		{ID: "e1", Session: "done", Outcome: tmuxrestore.OutcomeRestored, Reason: tmuxrestore.ReasonAlreadyRestored},
		{ID: "e2", Session: "work", Outcome: tmuxrestore.OutcomePartial, Panes: []tmuxrestore.PaneReport{
			{Window: 0, Pane: 0, Status: tmuxrestore.LaunchNone, Note: "directory missing"},
			{Window: 0, Pane: 1, Agent: "claude", Status: tmuxrestore.LaunchNone, Note: "conversation not found"},
			{Window: 1, Pane: 0, Agent: "codex", Status: tmuxrestore.LaunchWaiting},
		}},
	}))

	assert.Equal(t, `done: already restored
work: partially restored
  window 0 pane 0: not started (directory missing)
  window 0 pane 1: claude not started (conversation not found)
  window 1 pane 0: codex waiting
`, out.String())
}
