package tmuxrestore

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// processesWithFiles is a process table that can list open files, as on
// Linux.
type processesWithFiles struct {
	fakeProcesses
	files map[int32][]string
}

func (p processesWithFiles) OpenFiles(_ context.Context, pid int32) ([]string, error) {
	return p.files[pid], nil
}

// countingProcesses counts process-tree scans.
type countingProcesses struct {
	fakeProcesses
	scans *int
}

func (p countingProcesses) Parents(ctx context.Context) (map[int32]int32, error) {
	*p.scans++
	return p.fakeProcesses.Parents(ctx)
}

func writeClaudeSession(t *testing.T, dir string, pid int32, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sessions"), 0o700))
	path := filepath.Join(dir, "sessions", strconv.Itoa(int(pid))+".json")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func paneSnapshot(pane Pane) *Snapshot {
	return &Snapshot{Windows: map[string]Window{"w": {Key: "w", Panes: []Pane{pane}}}}
}

const codexRollout = "/home/user/.codex/sessions/2026/11/20/rollout-2026-11-20T08-15-12-01a1f94f-b341-7d21-ba7d-6a7055f5baae.jsonl"

func TestDiscoverReadsConversationFromRunningAgent(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 30, `{"pid":30,"sessionId":"c-live","cwd":"/src"}`)
	writeClaudeSession(t, claudeDir, 31, `{"pid":99,"sessionId":"c-other"}`)
	writeClaudeSession(t, claudeDir, 32, `{"pid":32,"sessionId":"c-suspended"}`)

	cases := []struct {
		name  string
		table ProcessTable
		want  *Record
	}{
		{
			name: "Claude Code names its conversation in its session file",
			table: fakeProcesses{
				10: proc(10, 1, "zsh"),
				20: proc(20, 10, "mise", "mise", "exec", "--", "claude"),
				30: proc(30, 20, "claude", "claude", "--model", "opus"),
			},
			want: &Record{
				Agent: "claude", ConversationID: "c-live",
				Process: &ProcessRef{PID: 30, StartMillis: 300}, Argv: []string{"claude", "--model", "opus"},
				RecordedAt: now.Unix(), Discovered: true,
			},
		},
		{
			name: "a session file left by another process names nothing",
			table: fakeProcesses{
				10: proc(10, 1, "zsh"),
				31: proc(31, 10, "claude", "claude"),
			},
		},
		{
			name: "Codex holds its rollout file open below its launcher",
			table: processesWithFiles{
				fakeProcesses: fakeProcesses{
					10: proc(10, 1, "bash"),
					20: proc(20, 10, "node", "node", "/usr/lib/node_modules/@openai/codex/bin/codex.js", "--yolo"),
					30: proc(30, 20, "codex-x86_64-unknown-linux-musl", "/usr/lib/codex-x86_64-unknown-linux-musl", "--yolo"),
				},
				files: map[int32][]string{30: {"/dev/null", codexRollout}},
			},
			want: &Record{
				Agent: "codex", ConversationID: "01a1f94f-b341-7d21-ba7d-6a7055f5baae",
				Process:        &ProcessRef{PID: 30, StartMillis: 300},
				Argv:           []string{"/usr/lib/codex-x86_64-unknown-linux-musl", "--yolo"},
				TranscriptPath: codexRollout, RecordedAt: now.Unix(), Discovered: true,
			},
		},
		{
			name: "two agents in one shell, one suspended, leave the pane unknown",
			table: fakeProcesses{
				10: proc(10, 1, "zsh"),
				30: proc(30, 10, "claude", "claude"),
				32: proc(32, 10, "claude", "claude"),
			},
		},
		{
			name: "Codex writing two conversations names neither",
			table: processesWithFiles{
				fakeProcesses: fakeProcesses{
					10: proc(10, 1, "bash"),
					30: proc(30, 10, "codex", "codex"),
				},
				files: map[int32][]string{30: {
					codexRollout,
					strings.Replace(codexRollout, "6a7055f5baae", "6a7055f5baaf", 1),
				}},
			},
		},
		{
			name: "Codex's shared app server names nothing",
			table: processesWithFiles{
				fakeProcesses: fakeProcesses{
					10: proc(10, 1, "bash"),
					30: proc(30, 10, "codex", "codex", "app-server"),
				},
				files: map[int32][]string{30: {codexRollout}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap := paneSnapshot(Pane{ID: "%1", PID: 10, Command: "node"})
			discover(t.Context(), snap, tc.table, claudeDir, now)
			assert.Equal(t, tc.want, snap.Windows["w"].Panes[0].Resume)
		})
	}
}

// A restored agent runs with other arguments than the person gave it. The next
// restore must still know about a flag that this one left out.
func TestDiscoverKeepsTheArgumentsOfARestoredAgent(t *testing.T) {
	launched := []string{"codex", "--only-read", "--yolo"}
	running := []string{"codex", "-s", "workspace-write"}
	table := processesWithFiles{
		fakeProcesses: fakeProcesses{
			10: proc(10, 1, "bash"),
			20: proc(20, 10, "node", "node", "/usr/lib/node_modules/@openai/codex/bin/codex.js", "-s", "workspace-write"),
			30: proc(30, 20, "codex", "codex", "-s", "workspace-write"),
		},
		files: map[int32][]string{30: {codexRollout}},
	}
	for name, tc := range map[string]struct {
		process ProcessRef
		saved   []string
		want    []string
	}{
		"the same process":      {ProcessRef{PID: 30, StartMillis: 300}, launched, launched},
		"its launcher":          {ProcessRef{PID: 20, StartMillis: 200}, launched, launched},
		"nothing saved earlier": {ProcessRef{PID: 30, StartMillis: 300}, nil, running},
		"an earlier process":    {ProcessRef{PID: 20, StartMillis: 1}, launched, running},
		"a process that ended":  {ProcessRef{PID: 25, StartMillis: 250}, launched, running},
	} {
		t.Run(name, func(t *testing.T) {
			snap := paneSnapshot(Pane{ID: "%1", PID: 10, Command: "node", Resume: &Record{
				Agent: "codex", ConversationID: "01a1f94f-b341-7d21-ba7d-6a7055f5baae",
				Process: &tc.process, Argv: tc.saved, Discovered: true,
			}})
			// The first save moves the record from the launcher to the agent.
			for range 2 {
				discover(t.Context(), snap, table, "", time.Now())
				got := snap.Windows["w"].Panes[0].Resume
				assert.Equal(t, tc.want, got.Argv)
				assert.Equal(t, int32(30), got.Process.PID)
			}
		})
	}
}

func TestDiscoverLeavesHookRecordsAndIdlePanesAlone(t *testing.T) {
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 30, `{"pid":30,"sessionId":"c-live"}`)
	scans := 0
	table := countingProcesses{fakeProcesses: fakeProcesses{
		10: proc(10, 1, "zsh"),
		30: proc(30, 10, "claude", "claude"),
	}, scans: &scans}
	hooked := &Record{Agent: "claude", ConversationID: "c-hook", RecordedAt: 1}

	atPrompt := paneSnapshot(Pane{ID: "%1", PID: 10, Command: "-zsh"})
	discover(t.Context(), atPrompt, table, claudeDir, time.Now())
	assert.Nil(t, atPrompt.Windows["w"].Panes[0].Resume)
	assert.Zero(t, scans, "a pane at its prompt costs no process scan")

	recorded := paneSnapshot(Pane{ID: "%1", PID: 10, Command: "claude", Resume: hooked})
	discover(t.Context(), recorded, table, claudeDir, time.Now())
	assert.Same(t, hooked, recorded.Windows["w"].Panes[0].Resume)
	assert.Zero(t, scans)
}

// A save of a live server records the conversation of an agent that has no
// hook record, so a restore after the server is lost resumes it.
func TestSaveRecordsConversationOfAgentWithoutHooks(t *testing.T) {
	f := newSaveFixture(t)
	panePID := startAgentPane(t, f.tm)
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 9001, `{"pid":9001,"sessionId":"c-unhooked"}`)
	procs := fakeProcesses{
		panePID: proc(panePID, 1, "sleep", "sleep", "600"),
		9001:    proc(9001, panePID, "claude", "claude"),
	}

	_, err := Save(t.Context(), SaveDeps{
		Tmux: f.tm, Store: f.store, Processes: procs, Protection: f.prs,
		ClaudeDir: claudeDir, Now: func() time.Time { return f.now },
	})
	require.NoError(t, err)
	killServerAndWait(t, f.tm)
	f.save(t)

	files := f.files(t)
	require.Len(t, files.Restorable.Entries, 1)
	entry := files.Restorable.Entries[0]
	resume := files.Restorable.Windows[entry.Session.Windows[0].Key].Window.Panes[0].Resume
	require.NotNil(t, resume)
	assert.Equal(t, "claude", resume.Agent)
	assert.Equal(t, "c-unhooked", resume.ConversationID)
}

func TestDiscoverSkipsTheConversationEndedOnPurpose(t *testing.T) {
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 30, `{"pid":30,"sessionId":"c-done"}`)
	table := fakeProcesses{10: proc(10, 1, "zsh"), 30: proc(30, 10, "claude", "claude")}

	for _, closed := range []string{"c-done", closedMarker("c-done", &ProcessRef{PID: 30, StartMillis: 300})} {
		snap := paneSnapshot(Pane{ID: "%1", PID: 10, Command: "claude", Closed: closed})
		discover(t.Context(), snap, table, claudeDir, time.Now())
		assert.Nil(t, snap.Windows["w"].Panes[0].Resume, closed)
	}
}

// A conversation ended on purpose and later resumed by hand in a new process
// is recorded again.
func TestDiscoverFindsAnEndedConversationResumedInANewProcess(t *testing.T) {
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 40, `{"pid":40,"sessionId":"c-done"}`)
	table := fakeProcesses{10: proc(10, 1, "zsh"), 40: proc(40, 10, "claude", "claude", "--resume", "c-done")}

	snap := paneSnapshot(Pane{
		ID: "%1", PID: 10, Command: "claude",
		Closed: closedMarker("c-done", &ProcessRef{PID: 30, StartMillis: 300}),
	})
	discover(t.Context(), snap, table, claudeDir, time.Now())

	resume := snap.Windows["w"].Panes[0].Resume
	require.NotNil(t, resume)
	assert.Equal(t, "c-done", resume.ConversationID)
}

// A restored pane keeps the record it was restored with in its pane option.
// When the person later runs another agent there without hooks and it exits,
// the save carries that newer conversation, not the restored one.
func TestCarryPrefersTheLatestDiscoveredConversation(t *testing.T) {
	restored := &Record{Agent: "claude", ConversationID: "c-a", Discovered: true}
	later := &Record{Agent: "claude", ConversationID: "c-b", Discovered: true}
	snap := paneSnapshot(Pane{ID: "%1", Resume: restored})
	carryDiscovered(snap, paneSnapshot(Pane{ID: "%1", Resume: later}))
	assert.Equal(t, later, snap.Windows["w"].Panes[0].Resume)

	moved := &Snapshot{Windows: map[string]Window{"other": {Key: "other", Panes: []Pane{{ID: "%1"}}}}}
	carryDiscovered(moved, paneSnapshot(Pane{ID: "%1", Resume: later}))
	assert.Equal(t, later, moved.Windows["other"].Panes[0].Resume, "a pane moved to another window keeps it")

	hooked := &Record{Agent: "claude", ConversationID: "c-a"}
	snap = paneSnapshot(Pane{ID: "%1", Resume: hooked})
	carryDiscovered(snap, paneSnapshot(Pane{ID: "%1", Resume: later}))
	assert.Equal(t, hooked, snap.Windows["w"].Panes[0].Resume, "a hook record stands")
}

// startAgentPane starts a session whose pane runs a long sleep, so it is
// not at a shell prompt, and returns the pane's first process.
func startAgentPane(t *testing.T, tm Tmux) int32 {
	t.Helper()
	startServer(t, tm, "-s", "work", "sleep 600")
	out, err := tm.Run(t.Context(), "display-message", "-p", "-t", "work", "#{pane_pid}")
	require.NoError(t, err)
	pid, err := strconv.ParseInt(strings.TrimSpace(out), 10, 32)
	require.NoError(t, err)
	return int32(pid)
}

func liveResume(t *testing.T, f *saveFixture) *Record {
	t.Helper()
	files := f.files(t)
	require.NotNil(t, files.Live)
	return files.Live.Windows[files.Live.Sessions[0].Windows[0].Key].Panes[0].Resume
}

// A conversation read earlier is dropped once a second one runs in the pane,
// as when the person suspends one agent and starts another: kwt cannot tell
// which one they were using.
func TestDiscoverDropsAnEarlierConversationOnceTwoRun(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 30, `{"pid":30,"sessionId":"c-a"}`)
	writeClaudeSession(t, claudeDir, 32, `{"pid":32,"sessionId":"c-b"}`)
	snap := paneSnapshot(Pane{ID: "%1", PID: 10, Command: "claude", Resume: &Record{
		Agent: "claude", ConversationID: "c-a", Process: &ProcessRef{PID: 30, StartMillis: 300}, Discovered: true,
	}})
	discover(t.Context(), snap, fakeProcesses{
		10: proc(10, 1, "zsh"),
		30: proc(30, 10, "claude", "claude"),
		32: proc(32, 10, "claude", "claude"),
	}, claudeDir, now)
	assert.Nil(t, snap.Windows["w"].Panes[0].Resume)
}

// An agent kwt discovered that exits as the machine shuts down, before tmux
// does, keeps its conversation for the same grace a hook record gets.
func TestSaveKeepsADiscoveredConversationThroughTheGrace(t *testing.T) {
	f := newSaveFixture(t)
	panePID := startAgentPane(t, f.tm)
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 9001, `{"pid":9001,"sessionId":"c-unhooked"}`)
	f.procs[panePID] = proc(panePID, 1, "sleep", "sleep", "600")
	f.procs[9001] = proc(9001, panePID, "claude", "claude")
	save := func() {
		_, err := Save(t.Context(), SaveDeps{
			Tmux: f.tm, Store: f.store, Processes: f.procs, Protection: f.prs,
			ClaudeDir: claudeDir, Now: func() time.Time { return f.now },
		})
		require.NoError(t, err)
	}

	save()
	require.NotNil(t, liveResume(t, f))

	delete(f.procs, 9001)
	save()
	require.NotNil(t, liveResume(t, f), "a save right after the agent exits keeps it")
	assert.Equal(t, "c-unhooked", liveResume(t, f).ConversationID)

	f.now = f.now.Add(goneGrace)
	save()
	assert.Nil(t, liveResume(t, f), "dropped once the agent has been gone for the grace")
}

// A hook that reports the person ended the conversation keeps a save from
// recording it again from the Claude process that is still exiting.
func TestHookEndKeepsTheExitingAgentFromBeingRediscovered(t *testing.T) {
	tm := privateSocket(t)
	panePID := startAgentPane(t, tm)
	pane, err := tm.Run(t.Context(), "display-message", "-p", "-t", "work", "#{pane_id}")
	require.NoError(t, err)
	claudeDir := t.TempDir()
	writeClaudeSession(t, claudeDir, 9001, `{"pid":9001,"sessionId":"c-2"}`)
	h := HookTracker{
		Tmux: tm, Pane: strings.TrimSpace(pane), Store: OpenStore(t.TempDir()),
		Processes: fakeProcesses{
			panePID: proc(panePID, 1, "sleep", "sleep", "600"),
			9001:    proc(9001, panePID, "claude", "claude"),
		},
		Protection: noProtection, ClaudeDir: claudeDir,
		Now: func() time.Time { return recordClock }, StartPID: 9001,
	}

	h.Track(t.Context(), claudeEvent("c-2"))
	end := claudeEvent("c-2")
	end.IsEnd, end.EndReason = true, "prompt_input_exit"
	h.Track(t.Context(), end)

	live := func() *Record {
		var files Files
		require.NoError(t, h.Store.WithLock(t.Context(), tm.Socket, func(f *Files) error {
			files = *f
			return nil
		}))
		require.NotNil(t, files.Live)
		return files.Live.Windows[files.Live.Sessions[0].Windows[0].Key].Panes[0].Resume
	}
	assert.Nil(t, live())

	// The person resumes the same conversation by hand, in a new process
	// whose hooks are gone.
	writeClaudeSession(t, claudeDir, 9002, `{"pid":9002,"sessionId":"c-2"}`)
	_, err = Save(t.Context(), SaveDeps{
		Tmux: tm, Store: h.Store, Protection: noProtection, ClaudeDir: claudeDir,
		Processes: fakeProcesses{
			panePID: proc(panePID, 1, "sleep", "sleep", "600"),
			9002:    proc(9002, panePID, "claude", "claude", "--resume", "c-2"),
		},
		Now: func() time.Time { return recordClock.Add(time.Minute) },
	})
	require.NoError(t, err)
	require.NotNil(t, live())
	assert.Equal(t, "c-2", live().ConversationID)
}
