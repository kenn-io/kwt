//go:build unix

package agentstate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveRexPaneTTY(t *testing.T) {
	daemon := "/codex-home/packages/app-server-daemon/bin/codex"
	// Detached Claude Code hook (tty == ??) whose parent holds ttys102 under Rex Server.
	table := map[int]procInfo{
		400: {ppid: 300, tty: "??", comm: "/opt/kwt/kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}},
		300: {ppid: 200, tty: "ttys102", comm: "/usr/local/bin/claude", name: "claude", argv: []string{"claude"}},
		200: {ppid: 100, tty: "ttys102", comm: "-zsh", name: "zsh", argv: []string{"-zsh"}},
		100: {ppid: 50, tty: "ttys100", comm: "/Applications/Rex.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex", name: "rex", argv: []string{"rex"}},
		50:  {ppid: 1, tty: "ttys100", comm: "zsh", name: "zsh", argv: []string{"zsh"}},
	}
	lookup := func(_ context.Context, pid int) (procInfo, error) { return table[pid], nil }

	tty, ok := resolveRexPaneTTY(t.Context(), 400, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/ttys102", tty)

	// Process directly under rex with no TTY must NOT inherit rex's own ttys100.
	table[401] = procInfo{ppid: 100, tty: "??", comm: "bg-worker", name: "bg-worker"}
	_, ok = resolveRexPaneTTY(t.Context(), 401, lookup)
	assert.False(t, ok)

	// Daemon reparented to PID 1 (not under rex) must fail closed.
	table[500] = procInfo{ppid: 1, tty: "??", comm: "codex-app-server", name: "codex"}
	table[501] = procInfo{ppid: 500, tty: "??", comm: "kwt", name: "kwt"}
	_, ok = resolveRexPaneTTY(t.Context(), 501, lookup)
	assert.False(t, ok)

	// Process in another terminal (no rex ancestor) must fail closed even with a TTY.
	table[600] = procInfo{ppid: 1, tty: "ttys005", comm: "iTerm2", name: "iTerm2"}
	table[601] = procInfo{ppid: 600, tty: "ttys005", comm: "claude", name: "claude"}
	_, ok = resolveRexPaneTTY(t.Context(), 601, lookup)
	assert.False(t, ok)

	// Shared Codex app-server started by pane A stays a descendant of pane A
	// while running hooks for pane B; both Record and Clear must produce no TTY.
	table[700] = procInfo{ppid: 200, tty: "ttys102", comm: "codex", name: "codex", argv: []string{"codex"}}
	table[705] = procInfo{ppid: 700, tty: "ttys102", comm: daemon, name: "codex", argv: []string{daemon, "app-server", "--managed-daemon"}}
	table[710] = procInfo{ppid: 705, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	_, ok = resolveRexPaneTTY(t.Context(), 710, lookup)
	assert.False(t, ok, "hook below shared Codex app-server started inside pane A must be rejected")

	// Verify both Record and Clear produce zero writes when resolved via this lookup.
	var writes []string
	rec := RexRecorder{
		blockID:     "block:01a1",
		termProgram: "rex",
		writeSequence: func(ctx context.Context, seq string) error {
			if _, allowed := resolveRexPaneTTY(ctx, 710, lookup); !allowed {
				return nil
			}
			writes = append(writes, seq)
			return nil
		},
	}
	require.NoError(t, rec.Record(t.Context(), "approval 1800000000 codex"))
	require.NoError(t, rec.Clear(t.Context()))
	assert.Empty(t, writes)

	// Hook below Codex running via npm wrapper as app-server must also be rejected.
	table[720] = procInfo{ppid: 200, tty: "ttys102", comm: "node", name: "node", argv: []string{"node", "/lib/@openai/codex/bin/codex.js", "app-server"}}
	table[721] = procInfo{ppid: 720, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	_, ok = resolveRexPaneTTY(t.Context(), 721, lookup)
	assert.False(t, ok)

	// Hook below Codex working in a directory named "app-server" is NOT an app-server.
	table[730] = procInfo{ppid: 200, tty: "ttys102", comm: "codex", name: "codex", argv: []string{"codex", "--no-daemon", "-C", "app-server", "--add-dir", "app-server"}}
	table[731] = procInfo{ppid: 730, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	tty, ok = resolveRexPaneTTY(t.Context(), 731, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/ttys102", tty)
}

func TestParsePSLineWithSpacesInPath(t *testing.T) {
	info, err := parsePSLine("  63750 ttys100  /Applications/Rex Beta.app/Contents/Helpers/Rex Server.rex/Contents/MacOS/rex\n")
	require.NoError(t, err)
	assert.Equal(t, 63750, info.ppid)
	assert.Equal(t, "ttys100", info.tty)
	assert.Equal(t, "rex", filepath.Base(info.comm))
}

func TestWriteTTYNonBlockingDeliversAndDropsOnBackpressure(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer func() {
		_ = slave.Close()
		_ = master.Close()
	}()

	// Successful delivery when master reads.
	seq := []byte(FormatRexOSC7501(Working, "claude"))
	got := make(chan []byte, 1)
	go func() {
		buf := make([]byte, len(seq)*4)
		n, _ := master.Read(buf)
		got <- buf[:n]
	}()
	require.NoError(t, writeTTYNonBlocking(slave.Name(), seq))
	select {
	case data := <-got:
		assert.Contains(t, string(data), "id=kwt:state=working:app=claude")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out reading OSC 7501 from PTY")
	}

	// Fill the slave PTY output buffer without reading master until EAGAIN.
	rawFD, err := syscall.Open(slave.Name(), syscall.O_WRONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = syscall.Close(rawFD) }()

	chunk := make([]byte, 4096)
	for i := range chunk {
		chunk[i] = 'x'
	}
	filled := false
	for range 256 {
		_, wErr := syscall.Write(rawFD, chunk)
		if errors.Is(wErr, syscall.EAGAIN) || errors.Is(wErr, syscall.EWOULDBLOCK) {
			filled = true
			break
		}
		if wErr != nil {
			t.Fatalf("unexpected error filling PTY buffer: %v", wErr)
		}
	}
	require.True(t, filled, "expected PTY slave buffer to hit EAGAIN without a reader")

	// Nonblocking write must drop immediately without parking on Go's netpoller.
	start := time.Now()
	err = writeTTYNonBlocking(slave.Name(), seq)
	elapsed := time.Since(start)
	require.NoError(t, err)
	assert.Less(t, elapsed, 200*time.Millisecond, "backpressured PTY write must not block")

	// Drain master asynchronously so slave/master close does not block on teardown.
	go func() { _, _ = io.Copy(io.Discard, master) }()
}

func TestRexRecorderLiveDetachedHookPreservesRootRecord(t *testing.T) {
	rexBin := os.Getenv("KWT_TEST_REX_BINARY")
	if rexBin == "" {
		if os.Getenv("KWT_TEST_REX_REQUIRED") == "1" {
			t.Fatal("KWT_TEST_REX_REQUIRED=1 but KWT_TEST_REX_BINARY is unset")
		}
		t.Skip("set KWT_TEST_REX_BINARY to run live Rex hook delivery test")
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
	srv.Dir = dir
	srv.Env = append(filteredEnv(os.Environ(), "TMUX", "TMUX_PANE", "SHELL", "ZDOTDIR"),
		"SHELL=/bin/sh",
		"ZDOTDIR="+dir,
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
