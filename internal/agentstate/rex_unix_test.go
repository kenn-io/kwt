//go:build unix

package agentstate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolvePaneTTY(t *testing.T) {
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

	rexOnly := paneTargets{rex: true}
	coreOnly := paneTargets{core: true}
	both := paneTargets{rex: true, core: true}

	tty, ok := resolvePaneTTY(t.Context(), 400, rexOnly, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/ttys102", tty)

	// The three cases below give every process a readable command line, so
	// each one is refused for the reason it names and not for a missing one.

	// A process the Rex server started with no terminal of its own must not
	// get the server's ttys100.
	table[401] = procInfo{ppid: 100, tty: "??", comm: "bg-worker", name: "bg-worker", argv: []string{"bg-worker"}}
	_, ok = resolvePaneTTY(t.Context(), 401, rexOnly, lookup)
	assert.False(t, ok, "the Rex server's own terminal must never be used")

	// An agent adopted by PID 1 keeps its terminal but has lost its rex
	// ancestor, so its detached hook reports nothing.
	table[500] = procInfo{ppid: 1, tty: "ttys102", comm: "claude", name: "claude", argv: []string{"claude"}}
	table[501] = procInfo{ppid: 500, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	_, ok = resolvePaneTTY(t.Context(), 501, rexOnly, lookup)
	assert.False(t, ok, "a terminal found below PID 1 with no rex ancestor must be refused")

	// An agent in another terminal app has a terminal and no rex ancestor.
	table[600] = procInfo{ppid: 1, tty: "ttys005", comm: "iTerm2", name: "iTerm2", argv: []string{"iTerm2"}}
	table[601] = procInfo{ppid: 600, tty: "ttys005", comm: "claude", name: "claude", argv: []string{"claude"}}
	_, ok = resolvePaneTTY(t.Context(), 601, rexOnly, lookup)
	assert.False(t, ok, "a terminal outside Rex must be refused")

	// Shared Codex app-server started by pane A stays a descendant of pane A
	// while running hooks for pane B; both Record and Clear must produce no TTY.
	table[700] = procInfo{ppid: 200, tty: "ttys102", comm: "codex", name: "codex", argv: []string{"codex"}}
	table[705] = procInfo{ppid: 700, tty: "ttys102", comm: daemon, name: "codex", argv: []string{daemon, "app-server", "--managed-daemon"}}
	table[710] = procInfo{ppid: 705, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	_, ok = resolvePaneTTY(t.Context(), 710, rexOnly, lookup)
	assert.False(t, ok, "hook below shared Codex app-server started inside pane A must be rejected")

	// Hook below Codex running via npm wrapper as app-server must also be rejected.
	table[720] = procInfo{ppid: 200, tty: "ttys102", comm: "node", name: "node", argv: []string{"node", "/lib/@openai/codex/bin/codex.js", "app-server"}}
	table[721] = procInfo{ppid: 720, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	_, ok = resolvePaneTTY(t.Context(), 721, rexOnly, lookup)
	assert.False(t, ok)

	// Hook below Codex working in a directory named "app-server" is NOT an app-server.
	table[730] = procInfo{ppid: 200, tty: "ttys102", comm: "codex", name: "codex", argv: []string{"codex", "--no-daemon", "-C", "app-server", "--add-dir", "app-server"}}
	table[731] = procInfo{ppid: 730, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	tty, ok = resolvePaneTTY(t.Context(), 731, rexOnly, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/ttys102", tty)

	// An ancestor whose command line cannot be read might be the shared
	// app-server, so the hook reports nothing.
	table[740] = procInfo{ppid: 200, tty: "ttys102", comm: "codex", name: "codex"}
	table[741] = procInfo{ppid: 740, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	_, ok = resolvePaneTTY(t.Context(), 741, rexOnly, lookup)
	assert.False(t, ok, "an ancestor with no readable command line must be rejected")

	// A Rex server that runs as another account hides its command line. The
	// walk stops at it by name and still finds the pane's terminal.
	table[800] = procInfo{ppid: 1, tty: "??", comm: "/usr/lib/rex/rex", name: "rex"}
	table[810] = procInfo{ppid: 800, tty: "pts/3", comm: "bash", name: "bash", argv: []string{"bash"}}
	table[820] = procInfo{ppid: 810, tty: "pts/3", comm: "claude", name: "claude", argv: []string{"claude"}}
	tty, ok = resolvePaneTTY(t.Context(), 820, rexOnly, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/pts/3", tty)

	// FreeBSD's ps prints "-" for a detached hook with no terminal. That is
	// not a terminal name, so the walk keeps looking and finds the parent's.
	table[830] = procInfo{ppid: 820, tty: "-", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	tty, ok = resolvePaneTTY(t.Context(), 830, rexOnly, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/pts/3", tty)

	// A detached hook inside a Herdr Core terminal resolves the TTY held by
	// the shell below herdr-core, never the server's own terminal.
	table[9000] = procInfo{ppid: 9010, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	table[9010] = procInfo{ppid: 9020, tty: "ttys001", comm: "/usr/local/bin/claude", name: "claude", argv: []string{"claude"}}
	table[9020] = procInfo{ppid: 9030, tty: "ttys001", comm: "-zsh", name: "zsh", argv: []string{"-zsh"}}
	table[9030] = procInfo{ppid: 9040, tty: "??", comm: "/Applications/Herdr Core.app/Contents/MacOS/herdr-core", name: "herdr-core", argv: []string{"herdr-core"}}
	table[9040] = procInfo{ppid: 1, tty: "ttys000", comm: "zsh", name: "zsh", argv: []string{"zsh"}}
	tty, ok = resolvePaneTTY(t.Context(), 9000, coreOnly, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/ttys001", tty)

	// A Core server launched via its hc binary name is recognized too.
	table[9050] = procInfo{ppid: 9051, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	table[9051] = procInfo{ppid: 9052, tty: "pts/4", comm: "claude", name: "claude", argv: []string{"claude"}}
	table[9052] = procInfo{ppid: 9053, tty: "pts/4", comm: "bash", name: "bash", argv: []string{"bash"}}
	table[9053] = procInfo{ppid: 1, tty: "??", comm: "/usr/local/bin/hc", name: "hc"}
	tty, ok = resolvePaneTTY(t.Context(), 9050, coreOnly, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/pts/4", tty)

	// Rex nested inside Core wins when both markers are valid because Rex is
	// the nearest server ancestor.
	table[9070] = procInfo{ppid: 9080, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	table[9080] = procInfo{ppid: 9090, tty: "ttys102", comm: "claude", name: "claude", argv: []string{"claude"}}
	table[9090] = procInfo{ppid: 9030, tty: "??", comm: "/Applications/Rex.app/Contents/MacOS/rex", name: "rex", argv: []string{"rex"}}
	tty, ok = resolvePaneTTY(t.Context(), 9070, both, lookup)
	require.True(t, ok)
	assert.Equal(t, "/dev/ttys102", tty)

	// An inherited HC_TERMINAL_ID alone must not authorize a write beneath a
	// nearest Rex server whose own Rex markers are absent or invalid.
	_, ok = resolvePaneTTY(t.Context(), 9070, coreOnly, lookup)
	assert.False(t, ok, "Core marker alone must not authorize a write beneath rex")

	// A nested terminal on a different TTY launched from a Core shell must be
	// rejected even though herdr-core is still an ancestor.
	table[9100] = procInfo{ppid: 9110, tty: "??", comm: "kwt", name: "kwt", argv: []string{"kwt", "agent-hook", "run"}}
	table[9110] = procInfo{ppid: 9120, tty: "pts/7", comm: "claude", name: "claude", argv: []string{"claude"}}
	table[9120] = procInfo{ppid: 9020, tty: "pts/7", comm: "nested-term", name: "nested-term", argv: []string{"nested-term"}}
	_, ok = resolvePaneTTY(t.Context(), 9100, coreOnly, lookup)
	assert.False(t, ok, "a nested terminal with a different TTY below Core must be rejected")
}

func TestWriteTTYNonBlockingWritesOnlyToTerminals(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-terminal")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	require.NoError(t, writeTTYNonBlocking(file, []byte(FormatRexClearOSC7501())))

	written, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Empty(t, written, "an escape sequence must never be written to a regular file")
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
	// Closing the master first discards what the slave still holds, so
	// closing the slave cannot wait for a reader.
	defer func() {
		_ = master.Close()
		_ = slave.Close()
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

	// Nothing reads the master, so a blocking write would never return.
	written := make(chan error, 1)
	go func() { written <- writeTTYNonBlocking(slave.Name(), seq) }()
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a write to a full terminal must return at once")
	}
}

type liveHookRecords struct {
	root     bool
	kwt      bool
	other    bool
	kwtApp   string
	kwtState string
	kwtKind  string
}

func requireLiveHookRecords(t *testing.T, read func() (liveHookRecords, bool), wantKWT bool) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		view, ok := read()
		if !assert.True(c, ok, "live records unavailable") {
			return
		}
		assert.True(c, view.root, "root record missing: %+v", view)
		assert.True(c, view.other, "other child record missing: %+v", view)
		assert.Equal(c, wantKWT, view.kwt, "unexpected kwt record presence: %+v", view)
		if wantKWT {
			assert.Equal(c, "claude", view.kwtApp, "last live records: %+v", view)
			assert.Equal(c, "blocked", view.kwtState, "last live records: %+v", view)
			assert.Equal(c, "permission", view.kwtKind, "last live records: %+v", view)
		}
	}, 5*time.Second, 50*time.Millisecond)
}

func writeDetachedHookScript(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(`printf '\033]7501;state=idle:app=rootprog\033\\'
printf '\033]7501;id=other:state=working:app=otherprog\033\\'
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
' "$1" "$2"
`), 0o700))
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
		// The test harness points gopsutil at an empty process table on
		// Linux. The hook reads its ancestors' command lines there.
		"HOST_PROC=/proc",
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
	script := filepath.Join(dir, "hook.sh")
	writeDetachedHookScript(t, script)
	helper := exec.CommandContext(t.Context(), rexBin, "-S", endpoint, "--autostart=false",
		"new", "hooktest", "--shell=none", "--", "/bin/sh", script, os.Args[0], clearFlag,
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

	readView := func() (liveHookRecords, bool) {
		recs, ok := readRecords()
		if !ok {
			return liveHookRecords{}, false
		}
		view := liveHookRecords{}
		for _, r := range recs {
			if r.ID == "" && r.App == "rootprog" && r.State == "idle" {
				view.root = true
			}
			if r.ID == RexRecordID {
				view.kwt = true
				view.kwtApp = r.App
				view.kwtState = r.State
				view.kwtKind = r.Kind
			}
			if r.ID == "other" {
				view.other = true
			}
		}
		return view, true
	}
	requireLiveHookRecords(t, readView, true)

	require.NoError(t, os.WriteFile(clearFlag, []byte("go"), 0o600))
	requireLiveHookRecords(t, readView, false)
}

func TestCoreRecorderLiveDetachedHookPreservesRootRecord(t *testing.T) {
	required := os.Getenv("KWT_TEST_CORE_REQUIRED") == "1"
	if os.Getenv("KWT_TEST_CORE_LIVE") != "1" {
		if required {
			t.Fatal("KWT_TEST_CORE_REQUIRED=1 but KWT_TEST_CORE_LIVE is unset")
		}
		t.Skip("set KWT_TEST_CORE_LIVE=1 to run isolated Core hook delivery test")
	}
	hc, err := exec.LookPath("hc")
	if err != nil {
		if required {
			t.Fatalf("KWT_TEST_CORE_REQUIRED=1 but hc is unavailable: %v", err)
		}
		t.Skip("hc not installed")
	}
	// A short /tmp path keeps the socket under the Unix path limit.
	dir, err := os.MkdirTemp("/tmp", "kwt-core-hook-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	// A private server with a minimal synthetic environment never reaches
	// the user's Core, and its terminals inherit no Rex or tmux variables.
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HC_SOCKET=" + filepath.Join(dir, "core.sock"),
		"HC_SESSION=kwt-core-hook-" + strconv.FormatInt(time.Now().UnixNano(), 36),
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "KWT_HOME"} {
		path := filepath.Join(dir, strings.ToLower(key))
		require.NoError(t, os.MkdirAll(path, 0o700))
		env = append(env, key+"="+path)
	}
	runHC := func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, hc, args...)
		cmd.Env = env
		return cmd.CombinedOutput()
	}
	output, err := runHC(t.Context(), "server", "start")
	require.NoError(t, err, "start isolated Core: %s", output)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		if output, err := runHC(ctx, "server", "stop"); err != nil {
			t.Errorf("stop isolated Core: %v: %s", err, output)
		}
	})

	script := filepath.Join(dir, "hook.sh")
	writeDetachedHookScript(t, script)
	clearFlag := filepath.Join(dir, "do-clear")
	output, err = runHC(t.Context(), "run", "--bg", "--json", "--name", "kwt-core-hook", "/bin/sh", script, os.Args[0], clearFlag)
	require.NoError(t, err, string(output))
	var started struct {
		Address string `json:"address"`
	}
	require.NoError(t, json.Unmarshal(output, &started), string(output))
	require.NotEmpty(t, started.Address)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		_, _ = runHC(ctx, "kill", started.Address)
	})

	type coreRecord struct {
		App   string `json:"app"`
		State string `json:"state"`
		Kind  string `json:"kind"`
	}
	type coreView struct {
		Status  *coreRecord           `json:"status"`
		Records map[string]coreRecord `json:"records"`
	}
	var last coreView
	readView := func() (liveHookRecords, bool) {
		output, err := runHC(t.Context(), "get", "--json", started.Address)
		last = coreView{}
		if err != nil || json.Unmarshal(output, &last) != nil {
			return liveHookRecords{}, false
		}
		kwt, hasKWT := last.Records[RexRecordID]
		root := last.Status != nil && last.Status.App == "rootprog" && last.Status.State == "idle"
		_, hasOther := last.Records["other"]
		return liveHookRecords{
			root:     root,
			kwt:      hasKWT,
			other:    hasOther,
			kwtApp:   kwt.App,
			kwtState: kwt.State,
			kwtKind:  kwt.Kind,
		}, true
	}
	requireLiveHookRecords(t, readView, true)

	require.NoError(t, os.WriteFile(clearFlag, []byte("go"), 0o600))
	requireLiveHookRecords(t, readView, false)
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
