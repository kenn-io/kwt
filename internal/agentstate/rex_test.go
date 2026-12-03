package agentstate

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
)

func TestFormatRexOSC7501(t *testing.T) {
	assert.Equal(t, "\x1b]7501;id=kwt:state=working:app=claude\x1b\\", FormatRexOSC7501(Working, "claude"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=blocked:kind=permission:app=claude\x1b\\", FormatRexOSC7501(Approval, "claude"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=blocked:kind=question:app=codex\x1b\\", FormatRexOSC7501(Input, "codex"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=done:app=agy\x1b\\", FormatRexOSC7501(Done, "agy"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=working\x1b\\", FormatRexOSC7501(Working, "bad:app;name"))
	assert.Equal(t, "", FormatRexOSC7501(State("bogus"), "claude"))
	assert.Equal(t, "\x1b]7501;id=kwt:state=clear\x1b\\", FormatRexClearOSC7501())
}

func TestRexRecorderGatesOnEnvironmentAndMapsHookEvents(t *testing.T) {
	var written []string
	rec := RexRecorder{
		blockID:     "block:01a1",
		termProgram: "rex",
		writeSequence: func(_ context.Context, seq string) error {
			written = append(written, seq)
			return nil
		},
	}
	handler := Handler{
		Agent:    agenthook.AgentClaude,
		Recorder: rec,
		Now:      func() time.Time { return time.Unix(1_800_000_000, 0) },
	}

	events := []string{
		claudePayload("SessionStart", `"source":"startup"`),
		claudePayload("UserPromptSubmit", `"prompt":"hi"`),
		claudePayload("PermissionRequest", `"tool_name":"Bash","tool_input":{}`),
		claudePayload("PreToolUse", `"tool_name":"AskUserQuestion","tool_input":{}`),
		claudePayload("Stop", ""),
		claudePayload("SessionEnd", `"reason":"prompt_input_exit"`),
	}
	for _, ev := range events {
		require.NoError(t, agenthook.Handle(t.Context(), agenthook.AgentClaude, strings.NewReader(ev), io.Discard, handler))
	}
	assert.Equal(t, []string{
		"\x1b]7501;id=kwt:state=clear\x1b\\",
		"\x1b]7501;id=kwt:state=working:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=blocked:kind=permission:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=blocked:kind=question:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=done:app=claude\x1b\\",
		"\x1b]7501;id=kwt:state=clear\x1b\\",
	}, written)

	// Nested tmux inside Rex skips Rex OSC reporting.
	nested := rec
	nested.tmux = "/tmp/tmux-501/default,1,0"
	written = nil
	require.NoError(t, nested.Record(t.Context(), "working 1800000000 claude"))
	assert.Empty(t, written)

	// Non-Rex terminal that inherited REX_BLOCK skips reporting.
	leaked := rec
	leaked.termProgram = "ghosthub"
	require.NoError(t, leaked.Record(t.Context(), "working 1800000000 claude"))
	assert.Empty(t, written)
}

func TestResolveRexPaneTTY(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix TTY ancestor walk")
	}
	// Detached Claude Code hook (tty == ??) whose parent holds ttys102 under Rex Server.
	table := map[int]procInfo{
		400: {ppid: 300, tty: "??", comm: "/opt/kwt/kwt"},
		300: {ppid: 200, tty: "ttys102", comm: "/usr/local/bin/claude"},
		200: {ppid: 100, tty: "ttys102", comm: "-zsh"},
		100: {ppid: 50, tty: "ttys100", comm: "/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex"},
		50:  {ppid: 1, tty: "ttys100", comm: "zsh"},
	}
	lookup := func(_ context.Context, pid int) (procInfo, error) { return table[pid], nil }

	tty, ok := resolveRexPaneTTY(t.Context(), 400, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/ttys102", tty)

	// Process directly under rex with no TTY must NOT inherit rex's own ttys100.
	table[401] = procInfo{ppid: 100, tty: "??", comm: "bg-worker"}
	_, ok = resolveRexPaneTTY(t.Context(), 401, lookup)
	assert.False(t, ok)

	// Daemon reparented to PID 1 (not under rex) must fail closed.
	table[500] = procInfo{ppid: 1, tty: "??", comm: "codex-app-server"}
	table[501] = procInfo{ppid: 500, tty: "??", comm: "kwt"}
	_, ok = resolveRexPaneTTY(t.Context(), 501, lookup)
	assert.False(t, ok)

	// Process in another terminal (no rex ancestor) must fail closed even with a TTY.
	table[600] = procInfo{ppid: 1, tty: "ttys005", comm: "iTerm2"}
	table[601] = procInfo{ppid: 600, tty: "ttys005", comm: "claude"}
	_, ok = resolveRexPaneTTY(t.Context(), 601, lookup)
	assert.False(t, ok)
}

func TestParsePSLineWithSpacesInPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix ps line parsing")
	}
	info, err := parsePSLine("  63750 ttys100  /Applications/Rex Beta.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex\n")
	require.NoError(t, err)
	assert.Equal(t, 63750, info.ppid)
	assert.Equal(t, "ttys100", info.tty)
	assert.Equal(t, "rex", filepath.Base(info.comm))
}

func TestRexRecorderLiveDetachedHookPreservesRootRecord(t *testing.T) {
	rexBin := os.Getenv("KWT_TEST_REX_BINARY")
	if rexBin == "" || runtime.GOOS == "windows" {
		t.Skip("set KWT_TEST_REX_BINARY on Unix to run live Rex hook delivery test")
	}
	dir, err := os.MkdirTemp("", "kwt-rex-hook-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for _, sub := range []string{"state", "data", "config"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, sub), 0o700))
	}
	sock := filepath.Join(dir, "rex.sock")
	endpoint := "unix://" + sock
	srv := exec.CommandContext(t.Context(), rexBin, "server", "run",
		"--listen", endpoint,
		"--state-dir", filepath.Join(dir, "state"),
		"--restore=false",
	)
	srv.Env = append(filteredEnv(os.Environ(), "TMUX", "TMUX_PANE"),
		"XDG_DATA_DIRS="+filepath.Join(dir, "data"),
		"XDG_DATA_HOME="+filepath.Join(dir, "data"),
		"XDG_CONFIG_HOME="+filepath.Join(dir, "config"),
	)
	require.NoError(t, srv.Start())
	t.Cleanup(func() {
		_ = srv.Process.Kill()
		_ = srv.Wait()
	})
	require.Eventually(t, func() bool {
		_, err := os.Stat(sock)
		return err == nil
	}, 5*time.Second, 25*time.Millisecond)

	clearFlag := filepath.Join(dir, "do-clear")
	// Run a helper inside a real GA Rex pane that emits a root record, then
	// forks with setsid() (like Claude Code) and calls RexRecorder with captured
	// stdout, waits for clearFlag, then clears only kwt's child record.
	helper := exec.CommandContext(t.Context(), rexBin, "-S", endpoint, "--autostart=false",
		"new", "hooktest", "--shell=none", "--", "/bin/sh", "-c",
		`printf '\033]7501;state=idle:app=rootprog\033\\'
python3 -c '
import os, subprocess, sys, time
def run_detached(action):
    pid = os.fork()
    if pid == 0:
        os.setsid()
        p = subprocess.run([sys.argv[1], "-test.run=^TestRexRecorderSubprocessHelper$"],
            env={**os.environ, "KWT_TEST_REX_HOOK_ACTION": action},
            capture_output=True)
        os._exit(p.returncode)
    _, st = os.waitpid(pid, 0)
    assert st == 0, f"{action} failed: {st}"

run_detached("record")
while not os.path.exists(sys.argv[2]):
    time.sleep(0.05)
run_detached("clear")
time.sleep(30)
' "`+os.Args[0]+`" "`+clearFlag+`"`,
	)
	out, err := helper.CombinedOutput()
	require.NoError(t, err, string(out))

	type programStatusRecord struct {
		ID    string `json:"id"`
		State string `json:"state"`
		Kind  string `json:"kind"`
		App   string `json:"app"`
	}
	type programStatusResp struct {
		Records []programStatusRecord `json:"records"`
	}

	readRecords := func() ([]programStatusRecord, bool) {
		listOut, err := exec.CommandContext(t.Context(), rexBin, "-S", endpoint, "--autostart=false",
			"api", "call", "session.list").Output()
		if err != nil {
			return nil, false
		}
		var sl struct {
			Sessions []struct {
				SessionID string `json:"session_id"`
			} `json:"sessions"`
		}
		if json.Unmarshal(listOut, &sl) != nil || len(sl.Sessions) == 0 {
			return nil, false
		}
		sid := sl.Sessions[0].SessionID
		viewOut, err := exec.CommandContext(t.Context(), rexBin, "-S", endpoint, "--autostart=false",
			"api", "call", "-s", sid, "session.view").Output()
		if err != nil {
			return nil, false
		}
		var sv struct {
			Windows []struct {
				FocusedBlockID string `json:"focused_block_id"`
			} `json:"windows"`
		}
		if json.Unmarshal(viewOut, &sv) != nil || len(sv.Windows) == 0 {
			return nil, false
		}
		bid := sv.Windows[0].FocusedBlockID
		stOut, err := exec.CommandContext(t.Context(), rexBin, "-S", endpoint, "--autostart=false",
			"api", "call", "-s", sid, "com.superlogical.terminal.program_status",
			`{"block_id":"`+bid+`"}`).Output()
		if err != nil {
			return nil, false
		}
		var resp programStatusResp
		if json.Unmarshal(stOut, &resp) != nil {
			return nil, false
		}
		return resp.Records, true
	}

	// Verify both root ("") and child ("kwt") records exist.
	var lastRecords []programStatusRecord
	require.Eventually(t, func() bool {
		recs, ok := readRecords()
		if !ok {
			return false
		}
		lastRecords = recs
		var hasRoot, hasKwt bool
		for _, r := range recs {
			if r.ID == "" && r.App == "rootprog" && r.State == "idle" {
				hasRoot = true
			}
			if r.ID == RexRecordID && r.App == "claude" && r.State == "blocked" && r.Kind == "permission" {
				hasKwt = true
			}
		}
		return hasRoot && hasKwt
	}, 5*time.Second, 50*time.Millisecond, "last records: %+v", lastRecords)

	// Signal the detached helper to clear id=kwt and verify rootprog stays intact.
	require.NoError(t, os.WriteFile(clearFlag, []byte("go"), 0o600))
	require.Eventually(t, func() bool {
		recs, ok := readRecords()
		if !ok {
			return false
		}
		lastRecords = recs
		var hasRoot, hasKwt bool
		for _, r := range recs {
			if r.ID == "" && r.App == "rootprog" {
				hasRoot = true
			}
			if r.ID == RexRecordID {
				hasKwt = true
			}
		}
		return hasRoot && !hasKwt
	}, 5*time.Second, 50*time.Millisecond, "last records after clear: %+v", lastRecords)
}

func filteredEnv(env []string, drop ...string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		skip := false
		for _, key := range drop {
			if strings.HasPrefix(entry, key+"=") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, entry)
		}
	}
	return out
}

func TestRexRecorderSubprocessHelper(t *testing.T) {
	action := os.Getenv("KWT_TEST_REX_HOOK_ACTION")
	if action == "" {
		t.Skip("helper")
	}
	rec := NewRexRecorder()
	switch action {
	case "record":
		require.NoError(t, rec.Record(t.Context(), "approval 1800000000 claude"))
	case "clear":
		require.NoError(t, rec.Clear(t.Context()))
	}
}
