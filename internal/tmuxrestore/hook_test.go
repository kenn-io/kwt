package tmuxrestore

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kwt/internal/agentstate"
)

func hookFixture(t *testing.T) (HookTracker, string) {
	t.Helper()
	tm := privateSocket(t)
	startServer(t, tm, "-s", "work")
	pane, err := tm.Run(t.Context(), "display-message", "-p", "-t", "work", "#{pane_id}")
	require.NoError(t, err)
	pane = strings.TrimSpace(pane)
	return HookTracker{
		Tmux:       tm,
		Pane:       pane,
		Store:      OpenStore(t.TempDir()),
		Processes:  fakeProcesses{},
		Protection: noProtection,
		Now:        func() time.Time { return recordClock },
	}, pane
}

func paneRecord(t *testing.T, h HookTracker) *Record {
	t.Helper()
	value, err := h.Tmux.Run(t.Context(), "show-options", "-p", "-q", "-v", "-t", h.Pane, ResumeOption)
	require.NoError(t, err)
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	record, err := DecodeRecord(value)
	require.NoError(t, err)
	return record
}

func TestHookTrackerRecordsAndSaves(t *testing.T) {
	h, _ := hookFixture(t)

	h.Track(t.Context(), claudeEvent("c-1"))
	record := paneRecord(t, h)
	require.NotNil(t, record)
	assert.Equal(t, "c-1", record.ConversationID)

	var files Files
	require.NoError(t, h.Store.WithLock(t.Context(), h.Tmux.Socket, func(f *Files) error {
		files = *f
		return nil
	}))
	require.NotNil(t, files.Live)
	pane := files.Live.Windows[files.Live.Sessions[0].Windows[0].Key].Panes[0]
	require.NotNil(t, pane.Resume)
	assert.Equal(t, "c-1", pane.Resume.ConversationID)

	h.Track(t.Context(), claudeEvent("c-2"))
	assert.Equal(t, "c-2", paneRecord(t, h).ConversationID)

	end := claudeEvent("c-2")
	end.IsEnd, end.EndReason = true, "prompt_input_exit"
	h.Track(t.Context(), end)
	assert.Nil(t, paneRecord(t, h))
}

// The handoff records Codex's launcher, and the first hook runs below the Codex
// that the launcher started.
func TestHookKeepsTheArgumentsOfARestoredAgent(t *testing.T) {
	h, pane := hookFixture(t)
	panePID, err := strconv.Atoi(strings.TrimSpace(mustRun(t, h.Tmux, "display-message", "-p", "-t", pane, "#{pane_pid}")))
	require.NoError(t, err)
	shell := int32(panePID)
	h.Processes = fakeProcesses{
		shell:   proc(shell, 1, "bash"),
		9000001: proc(9000001, shell, "node", "node", "/usr/lib/node_modules/@openai/codex/bin/codex.js", "-s", "workspace-write"),
		9000002: proc(9000002, 9000001, "codex", "codex", "-s", "workspace-write"),
	}
	h.StartPID = 9000002
	launched := []string{"codex", "--only-read", "--yolo"}
	setResume(t, h.Tmux, pane, Record{
		Agent: "codex", ConversationID: "x-1", Argv: launched, RecordedAt: 1,
		Process: &ProcessRef{PID: 9000001, StartMillis: 90000010},
	})

	h.Track(t.Context(), Event{Agent: "codex", ConversationID: "x-1"})

	got := paneRecord(t, h)
	assert.Equal(t, launched, got.Argv)
	assert.Equal(t, int32(9000002), got.Process.PID)

	h.Track(t.Context(), Event{Agent: "codex", ConversationID: "x-2"})
	assert.Equal(t, []string{"codex", "-s", "workspace-write"}, paneRecord(t, h).Argv, "a new conversation starts over")
}

func TestHookTrackerSavesAgainWhenTheRecordChangesOrTheSnapshotAges(t *testing.T) {
	// An agent fires a hook around every tool call, so a hook that learned
	// nothing new leaves a snapshot saved moments ago alone.
	h, _ := hookFixture(t)
	now := recordClock
	h.Now = func() time.Time { return now }
	saved := func() string {
		var name string
		require.NoError(t, h.Store.WithLock(t.Context(), h.Tmux.Socket, func(f *Files) error {
			name = f.Live.Sessions[0].Name
			return nil
		}))
		return name
	}
	track := func(conversation string) {
		ev := claudeEvent(conversation)
		ev.Now = now
		h.Track(t.Context(), ev)
	}
	rename := func(from, to string) { mustRun(t, h.Tmux, "rename-session", "-t", from, to) }

	track("c-1")
	require.Equal(t, "work", saved())

	rename("work", "second")
	now = now.Add(time.Second)
	track("c-1")
	assert.Equal(t, "work", saved(), "the same conversation a second later")

	now = now.Add(hookSaveInterval)
	track("c-1")
	assert.Equal(t, "second", saved(), "the snapshot has aged")

	rename("second", "third")
	now = now.Add(time.Second)
	track("c-2")
	assert.Equal(t, "third", saved(), "a new conversation is saved at once")

	// The saved activity tells a restore which turns a restart cut short,
	// so a change of activity is saved at once, even in a tool event that
	// changed nothing else: a question for the person, or work resuming
	// after an approval.
	activity := func(value string) {
		mustRun(t, h.Tmux, "set-option", "-p", "-t", h.Pane, agentstate.Option, value)
	}
	for i, value := range []string{
		"working 1 claude", "input 2 claude", "approval 3 claude", "working 4 claude", "done 5 claude",
	} {
		name := "activity-" + strconv.Itoa(i)
		rename(saved(), name)
		activity(value)
		now = now.Add(time.Second)
		track("c-2")
		assert.Equal(t, name, saved(), "activity %q is saved at once", value)
	}

	rename(saved(), "same-activity")
	activity("done 6 claude")
	now = now.Add(time.Second)
	track("c-2")
	assert.Equal(t, "activity-4", saved(), "a new time for the same activity waits")
}

func TestHookTrackerSkipsTheSaveWhenTheLockIsHeld(t *testing.T) {
	h, _ := hookFixture(t)
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.Store.WithLock(t.Context(), h.Tmux.Socket, func(*Files) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	var unlockOnce sync.Once
	unlock := func() {
		unlockOnce.Do(func() {
			close(release)
			<-done
		})
	}
	defer unlock()

	h.Deadline = time.Now().Add(300 * time.Millisecond)
	h.Track(t.Context(), claudeEvent("c-1"))
	select {
	case <-done:
		require.FailNow(t, "lock holder exited before Track returned")
	default:
	}
	require.NotNil(t, paneRecord(t, h), "the pane record is written before the save")

	unlock()
	require.NoError(t, h.Store.WithLock(t.Context(), h.Tmux.Socket, func(f *Files) error {
		assert.Nil(t, f.Live, "save was skipped while the lock was held")
		return nil
	}))
}

func TestHookTrackerIgnoresPanesOutsideTmux(t *testing.T) {
	// An empty target is tmux's current pane, so an agent outside tmux
	// would otherwise record its conversation on whatever pane that is.
	h, pane := hookFixture(t)
	h.Pane = ""

	h.Track(t.Context(), claudeEvent("c-1"))

	h.Pane = pane
	assert.Nil(t, paneRecord(t, h))
	require.NoError(t, h.Store.WithLock(t.Context(), h.Tmux.Socket, func(f *Files) error {
		assert.Nil(t, f.Live, "nothing is saved")
		return nil
	}))
}
