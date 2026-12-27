package tmuxrestore

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claimFixture has a waiting launch of the test binary, a program that
// exists on every platform.
func claimFixture(t *testing.T) (Store, string, string) {
	t.Helper()
	program, err := os.Executable()
	require.NoError(t, err)
	store := OpenStore(t.TempDir())
	var id string
	update(t, store, func(f *Files) error {
		entry := launchingEntry(f, "30", 100, nil)
		entry.Launches = []PaneLaunch{
			{PaneID: "%4", Status: LaunchWaiting, Argv: []string{program, "--resume", "c-1"}, Dir: "/src"},
			{PaneID: "%5", Status: LaunchNone},
		}
		id = entry.ID
		return nil
	})
	return store, id, program
}

func TestClaimHandsTheLaunchToItsPaneOnce(t *testing.T) {
	store, id, program := claimFixture(t)

	target, err := Claim(t.Context(), store, storeSocket, id, 0, "%4", "30")
	require.NoError(t, err)
	assert.Equal(t, ExecTarget{Path: program, Argv: []string{program, "--resume", "c-1"}, Dir: "/src"}, target)
	assert.Equal(t, LaunchStarted, read(t, store).Restorable.Entries[0].Launches[0].Status)

	_, err = Claim(t.Context(), store, storeSocket, id, 0, "%4", "30")
	assert.ErrorContains(t, err, "already started")
}

func TestLaunchRecordsAProgramThatCannotStart(t *testing.T) {
	store := OpenStore(t.TempDir())
	var id string
	update(t, store, func(f *Files) error {
		entry := launchingEntry(f, "30", 100, nil)
		entry.Launches = []PaneLaunch{{PaneID: "%4", Status: LaunchWaiting, Argv: []string{filepath.Join(t.TempDir(), "gone")}}}
		id = entry.ID
		return nil
	})

	_, err := Claim(t.Context(), store, storeSocket, id, 0, "%4", "30")

	require.Error(t, err)
	l := read(t, store).Restorable.Entries[0].Launches[0]
	assert.Equal(t, LaunchFailed, l.Status, "the launch is never reported started")
	assert.Contains(t, l.Note, "did not start")
	_, err = Claim(t.Context(), store, storeSocket, id, 0, "%4", "30")
	assert.ErrorContains(t, err, "nothing to start", "a failed launch runs once too")
}

// Codex 0.164 and later refuse the value and take the policy from the
// conversation. Codex 0.145 needs the flag.
func TestLaunchLeavesOutAnApprovalValueThatCodexRefuses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake Codex is a POSIX shell script")
	}
	dir := t.TempDir()
	codex := func(name, script string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700)) //nolint:gosec // The fake must be executable.
		return path
	}
	refuses := func(version string) string {
		return codex(version, `case "$*" in "-a untrusted --version") exit 2;; --version) echo "codex-cli `+version+`";; *) exit 9;; esac`)
	}
	for _, tc := range []struct{ name, program, argv, want string }{
		{"refused", refuses("0.160.0"), "codex -s read-only -a untrusted resume x", "codex -s read-only resume x"},
		{"refused by a version that forgets the policy", refuses("0.159.3"), "codex -a untrusted resume x", "codex -a untrusted resume x"},
		{"refused, and not in the conversation", refuses("0.160.1"), "codex --ask-for-approval untrusted resume x", "codex --ask-for-approval untrusted resume x"},
		{"accepted", codex("old", "exit 0"), "codex -a untrusted resume x", "codex -a untrusted resume x"},
		{"another failure", codex("broken", "exit 1"), "codex -a untrusted resume x", "codex -a untrusted resume x"},
		{"current value", codex("unused", "exit 2"), "codex -a never resume x", "codex -a never resume x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := supportedArgs(t.Context(), ExecTarget{Path: tc.program, Argv: strings.Fields(tc.argv), Dir: dir})
			assert.Equal(t, tc.want, strings.Join(got, " "))
		})
	}
}

func TestClaimRejectsTheWrongPane(t *testing.T) {
	cases := []struct {
		name   string
		id     string
		launch int
		pane   string
		server string
		want   string
	}{
		{"another pane", "", 0, "%9", "30", "not the restored pane"},
		{"another server", "", 0, "%4", "31", "not the restored pane"},
		{"a pane with nothing to start", "", 1, "%5", "30", "nothing to start"},
		{"an unknown launch", "", 7, "%4", "30", "no such launch"},
		{"an unknown entry", "nope", 0, "%4", "30", "no restore"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, id, _ := claimFixture(t)
			if tc.id != "" {
				id = tc.id
			}
			_, err := Claim(t.Context(), store, storeSocket, id, tc.launch, tc.pane, tc.server)
			assert.ErrorContains(t, err, tc.want)
			if tc.id == "" {
				assert.Equal(t, LaunchWaiting, read(t, store).Restorable.Entries[0].Launches[0].Status)
			}
		})
	}
}

func TestSafeKwtPath(t *testing.T) {
	for path, safe := range map[string]bool{
		"/usr/local/bin/kwt":                        true,
		"/Applications/Ghosthub.app/Contents/kwt":   true,
		"/Users/me/Library/Application Support/kwt": true,
		"/home/me/.local/bin/kwt_1.2+x":             true,
		"/Users/José/bin/kwt":                       true,
		"/home/用户/bin/kwt":                          true,
		"/opt/a\u00a0b/kwt":                         false,
		"/opt/a\u202eb/kwt":                         false,
		"kwt":                                       false,
		"/opt/it's/kwt":                             false,
		"/opt/a\\b/kwt":                             false,
		"/opt/$(x)/kwt":                             false,
		"/opt/new\nline":                            false,
	} {
		assert.Equal(t, safe, safeKwtPath(path), path)
	}
}

// A restored pane's record names the process from before the server was
// lost. Once the handoff names itself, saves keep the conversation for as
// long as the agent it becomes runs, though Codex reports nothing until the
// person sends a message.
func TestAnAdoptedRecordOutlivesTheGrace(t *testing.T) {
	f := newSaveFixture(t)
	panePID := startAgentPane(t, f.tm)
	f.procs[panePID] = proc(panePID, 1, "sleep", "sleep", "600")
	f.procs[9002] = proc(9002, panePID, "codex", "codex", "resume", "c-1")
	pane := strings.TrimSpace(mustRun(t, f.tm, "display-message", "-p", "-t", "work", "#{pane_id}"))
	restored := Record{
		Agent: "codex", ConversationID: "c-1", Argv: []string{"codex", "resume", "c-1"},
		Process: &ProcessRef{PID: 4242, StartMillis: 1}, RecordedAt: 1,
	}
	setResume(t, f.tm, pane, restored)

	require.NoError(t, AdoptRecord(t.Context(), f.tm, f.procs, pane, 9002, f.now))
	f.save(t)
	f.now = f.now.Add(goneGrace)
	f.save(t)

	got := liveResume(t, f)
	require.NotNil(t, got, "the resumed conversation is still saved")
	assert.Equal(t, &ProcessRef{PID: 9002, StartMillis: 90020}, got.Process)
	assert.Equal(t, restored.Argv, got.Argv)
}

// A save between the restore and the handoff keeps the discovered record with
// the old process. Codex does not name its conversation until it writes to
// it, so later saves cannot read it again; they must keep the adopted process
// rather than the earlier save's copy.
func TestAnAdoptedDiscoveredRecordOutlivesAnEarlierSave(t *testing.T) {
	f := newSaveFixture(t)
	panePID := startAgentPane(t, f.tm)
	f.procs[panePID] = proc(panePID, 1, "sleep", "sleep", "600")
	pane := strings.TrimSpace(mustRun(t, f.tm, "display-message", "-p", "-t", "work", "#{pane_id}"))
	restored := Record{
		Agent: "codex", ConversationID: "c-1", Argv: []string{"codex", "resume", "c-1"},
		Process: &ProcessRef{PID: 4242, StartMillis: 1}, RecordedAt: 1, Discovered: true,
	}
	setResume(t, f.tm, pane, restored)
	f.save(t)

	f.procs[9002] = proc(9002, panePID, "codex", "codex", "resume", "c-1")
	require.NoError(t, AdoptRecord(t.Context(), f.tm, f.procs, pane, 9002, f.now))
	f.save(t)
	f.now = f.now.Add(goneGrace)
	f.save(t)

	got := liveResume(t, f)
	require.NotNil(t, got, "the resumed conversation is still saved")
	assert.Equal(t, &ProcessRef{PID: 9002, StartMillis: 90020}, got.Process)
}
