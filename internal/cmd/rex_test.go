package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/cmd/cmdtest"
	"go.kenn.io/kwt/rex"
)

func TestRexListingTreatsAMissingOrStoppedRexAsEmpty(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	t.Setenv("REX_SERVER", "")

	listing, err := rexListing(t.Context(), []string{filepath.Join(t.TempDir(), "missing")})
	require.NoError(t, err)
	assert.Equal(t, "not_installed", listing.Status)
	assert.NotNil(t, listing.Sessions, "JSON lists no sessions rather than null")
	assert.NotNil(t, listing.Terminals, "JSON lists no terminals rather than null")

	stopped := filepath.Join(t.TempDir(), "rex")
	require.NoError(t, os.WriteFile(stopped, []byte("#!/bin/sh\nexit 1\n"), 0o700)) //nolint:gosec // Test executable.
	listing, err = rexListing(t.Context(), []string{stopped})
	require.NoError(t, err)
	assert.Equal(t, "not_running", listing.Status)
	assert.NotNil(t, listing.Sessions)
	assert.Empty(t, listing.Sessions)
	assert.Empty(t, listing.Terminals)
}

func TestRexListingTreatsAStoppedServerSocketAsNotRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	// Unix socket paths are short, so use a short directory.
	dir, err := os.MkdirTemp("", "rex")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	missing := filepath.Join(dir, "missing.sock")
	refusing := filepath.Join(dir, "stopped.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: refusing, Net: "unix"})
	require.NoError(t, err)
	listener.SetUnlinkOnClose(false)
	require.NoError(t, listener.Close())

	for _, socket := range []string{missing, refusing} {
		t.Setenv("REX_SERVER", "unix://"+socket)
		listing, err := rexListing(t.Context(), nil)
		require.NoError(t, err, socket)
		assert.Equal(t, "not_running", listing.Status, socket)
		assert.Empty(t, listing.Sessions)
		assert.Empty(t, listing.Terminals)
	}
}

func TestRexListingTreatsAStoppedNetworkServerAsNotRunning(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	t.Setenv("REX_SERVER", "http://"+address)
	listing, err := rexListing(t.Context(), nil)

	require.NoError(t, err)
	assert.Equal(t, "not_running", listing.Status)
}

func TestRexControlValidation(t *testing.T) {
	t.Setenv("REX_SERVER", "")
	for _, id := range []string{"block:01a1", "--help", "window:", "window:a b"} {
		err := runRexControl(t.Context(), id, "", nil, strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "is not a Rex window ID", id)
	}
	for _, id := range []string{"window:01a1", "--help", "session:", "session:a b"} {
		err := runRexControl(t.Context(), "", id, nil, strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "is not a Rex session ID", id)
	}
	err := runRexControl(t.Context(), "", "", nil, strings.NewReader(""), io.Discard)
	require.ErrorContains(t, err, "pass WINDOW_ID or --session")
	err = runRexControl(t.Context(), "window:01a1", "session:01a1", nil, strings.NewReader(""), io.Discard)
	require.ErrorContains(t, err, "not both")
}

func TestRexControlReportsAStoppedServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	dir, err := os.MkdirTemp("", "rex")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("REX_SERVER", "unix://"+filepath.Join(dir, "missing.sock"))

	err = runRexControl(t.Context(), "window:01a1", "", nil, strings.NewReader(""), io.Discard)
	require.ErrorIs(t, err, rex.ErrNotRunning)

	err = runRexControl(t.Context(), "", "session:01a1", nil, strings.NewReader(""), io.Discard)
	require.ErrorIs(t, err, rex.ErrNotRunning)
}

func TestRexNewRefusesAnythingButASessionID(t *testing.T) {
	t.Setenv("REX_SERVER", "")
	for _, id := range []string{"window:01a1", "--help", "session:", "session:a b"} {
		err := runRexNew(t.Context(), rex.NewWindowOptions{SessionID: id}, nil, io.Discard)
		require.ErrorContains(t, err, "is not a Rex session ID", id)
	}
}

func TestRexNewReportsAStoppedServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rex servers run on macOS, Linux, and FreeBSD")
	}
	dir, err := os.MkdirTemp("", "rex")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("REX_SERVER", "unix://"+filepath.Join(dir, "missing.sock"))

	err = runRexNew(t.Context(), rex.NewWindowOptions{}, nil, io.Discard)
	require.ErrorIs(t, err, rex.ErrNotRunning)
}

func TestRexOneShotValidationAndNotFoundExitCode(t *testing.T) {
	t.Setenv("REX_SERVER", "")

	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{}, []string{"window:1", "name"}, nil, io.Discard), "is not a Rex session ID")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{}, []string{"session:1"}, nil, io.Discard), "SESSION_ID and LABEL")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{sessionID: "session:1"}, []string{"session:1", "name"}, nil, io.Discard), "only be used with --window")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowID: "session:1"}, []string{"name"}, nil, io.Discard), "is not a Rex window ID")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowID: "window:1", sessionID: "bad"}, []string{"name"}, nil, io.Discard), "is not a Rex session ID")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowID: "window:1"}, []string{"a", "b"}, nil, io.Discard), "single positional argument")
	// An empty --window, such as an unset shell variable, must not turn a
	// window rename into a session rename.
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowSet: true}, []string{"session:1", "name"}, nil, io.Discard), "single positional argument")
	require.ErrorContains(t, runRexRename(t.Context(), rexRenameOptions{windowSet: true}, []string{"name"}, nil, io.Discard), "is not a Rex window ID")

	require.ErrorContains(t, runRexClose(t.Context(), "session:1", "", false, nil, io.Discard), "is not a Rex window ID")
	require.ErrorContains(t, runRexClose(t.Context(), "window:1", "bad", false, nil, io.Discard), "is not a Rex session ID")
	require.ErrorContains(t, runRexKill(t.Context(), "window:1", false, nil, io.Discard), "is not a Rex session ID")

	for _, target := range []error{rex.ErrSessionNotFound, rex.ErrWindowNotFound} {
		wrapped := wrapRexError(target)
		var coded interface{ ExitCode() int }
		require.ErrorAs(t, wrapped, &coded)
		assert.Equal(t, 3, coded.ExitCode())
	}
	uncertain := wrapRexError(rex.ErrKillOutcomeUncertain)
	var coded interface{ ExitCode() int }
	require.ErrorAs(t, uncertain, &coded)
	assert.Equal(t, 4, coded.ExitCode())
	other := wrapRexError(errors.New("transport dropped"))
	var otherCoded interface{ ExitCode() int }
	assert.False(t, errors.As(other, &otherCoded))
}

func TestRexOneShotSubprocessExitCodesAndLeadingDashLabel(t *testing.T) {
	// The server handler runs on its own goroutine.
	var labels sync.Mutex
	var seenLabels []string
	currentLabel := "initial"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			Subprotocols: []string{"rex.control.v1"},
		})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		var hello struct {
			Type string `json:"type"`
		}
		if err := wsjson.Read(r.Context(), conn, &hello); err != nil || hello.Type != "hello" {
			return
		}
		if err := wsjson.Write(r.Context(), conn, map[string]any{
			"type":     "welcome",
			"protocol": "rex.control.v1",
		}); err != nil {
			return
		}
		for {
			var req struct {
				ID      string          `json:"id"`
				Method  string          `json:"method"`
				Payload json.RawMessage `json:"payload"`
			}
			if err := wsjson.Read(r.Context(), conn, &req); err != nil {
				return
			}
			writeReply := func(result any, code, msg string) {
				resp := map[string]any{"type": "response", "id": req.ID}
				if code != "" {
					resp["error"] = map[string]any{"code": code, "message": msg}
				} else {
					resp["payload"] = result
				}
				_ = wsjson.Write(r.Context(), conn, resp)
			}
			switch req.Method {
			case "session.attach":
				var p struct {
					SessionID string `json:"session_id"`
				}
				_ = json.Unmarshal(req.Payload, &p)
				if p.SessionID == "session:missing" {
					writeReply(nil, "session_not_found", "no such session")
					continue
				}
				labels.Lock()
				label := currentLabel
				labels.Unlock()
				writeReply(map[string]any{"view": map[string]any{"session_id": p.SessionID, "label": label}}, "", "")
			case "session.set_label":
				var p struct {
					Label string `json:"label"`
				}
				_ = json.Unmarshal(req.Payload, &p)
				labels.Lock()
				seenLabels = append(seenLabels, p.Label)
				currentLabel = strings.TrimSpace(p.Label)
				labels.Unlock()
				writeReply(map[string]any{}, "", "")
			case "session.view":
				labels.Lock()
				label := currentLabel
				labels.Unlock()
				writeReply(map[string]any{"session_id": "session:live", "label": label}, "", "")
			case "session.destroy":
				var p struct {
					SessionID string `json:"session_id"`
				}
				_ = json.Unmarshal(req.Payload, &p)
				if p.SessionID == "session:drop" {
					// Simulate Rex dropping the WebSocket after receiving session.destroy.
					_ = conn.CloseNow()
					return
				}
				writeReply(map[string]any{}, "", "")
			case "session.detach":
				writeReply(map[string]any{}, "", "")
			default:
				writeReply(nil, "method_not_found", "unknown")
			}
		}
	}))
	defer srv.Close()

	binary := buildDaemonTestBinary(t, cmdtest.Build{Name: "kwt"})
	home := cmdtest.NewHome(t, "")
	run := func(args ...string) (string, string, error) {
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Env = append(os.Environ(), "KWT_HOME="+home, "REX_SERVER="+srv.URL)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// Leading-dash label after -- must not be parsed as a flag, and JSON
	// returns Rex's trimmed effective label.
	stdout, stderr, err := run("rex", "rename", "--json", "session:live", "--", "  -dash-name  ")
	require.NoError(t, err, stderr)
	labels.Lock()
	assert.Equal(t, []string{"  -dash-name  "}, seenLabels)
	labels.Unlock()
	var renamed rexRenameOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &renamed))
	assert.Equal(t, rexRenameOutput{SessionID: "session:live", Label: "-dash-name"}, renamed)

	// Missing session on kill returns exit status 3.
	_, _, err = run("rex", "kill", "session:missing")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())

	// Dropped WebSocket reply after session.destroy returns exit status 4.
	_, _, err = run("rex", "kill", "session:drop")
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 4, exitErr.ExitCode())

	// Invalid --session on attach fails with exit status 1 before TTY checks.
	_, stderr, err = run("rex", "attach", "--session", "not-a-session", "block:01a1")
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, stderr, "is not a Rex session ID")
}

func TestRexCLISubprocessLiveGA(t *testing.T) {
	rexBin := os.Getenv("KWT_TEST_REX_BINARY")
	if rexBin == "" || runtime.GOOS == "windows" {
		if os.Getenv("KWT_TEST_REX_REQUIRED") == "1" {
			t.Fatal("KWT_TEST_REX_REQUIRED=1 but KWT_TEST_REX_BINARY is unset or unsupported")
		}
		t.Skip("set KWT_TEST_REX_BINARY on Unix to run live GA Rex CLI test")
	}
	dir, err := os.MkdirTemp("", "kwt-rex-cli-")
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
	srv.Env = append(os.Environ(),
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

	binary := buildDaemonTestBinary(t, cmdtest.Build{Name: "kwt"})
	home := cmdtest.NewHome(t, "")
	run := func(args ...string) (string, string, error) {
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Env = append(os.Environ(), "KWT_HOME="+home, "REX_SERVER="+endpoint)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err
	}

	// Create session + second window.
	out, stderr, err := run("rex", "new", "--label", "alpha", "--cwd", dir)
	require.NoError(t, err, stderr)
	var first rex.Created
	require.NoError(t, json.Unmarshal([]byte(out), &first))

	out, stderr, err = run("rex", "new", "--session", first.SessionID, "--label", "beta", "--cwd", dir)
	require.NoError(t, err, stderr)
	var second rex.Created
	require.NoError(t, json.Unmarshal([]byte(out), &second))
	assert.Equal(t, first.SessionID, second.SessionID)

	// Rename session and second window with leading-dash labels.
	out, stderr, err = run("rex", "rename", "--json", first.SessionID, "--", "-session-dash")
	require.NoError(t, err, stderr)
	var renamed rexRenameOutput
	require.NoError(t, json.Unmarshal([]byte(out), &renamed))
	assert.Equal(t, "-session-dash", renamed.Label)

	out, stderr, err = run("rex", "rename", "--json", "--window", second.WindowID, "--session", first.SessionID, "--", "-win-dash")
	require.NoError(t, err, stderr)
	require.NoError(t, json.Unmarshal([]byte(out), &renamed))
	assert.Equal(t, second.WindowID, renamed.WindowID)
	assert.Equal(t, "-win-dash", renamed.Label)

	// List shows updated session label, two windows, and per-terminal statuses map.
	out, stderr, err = run("rex", "ls", "--json")
	require.NoError(t, err, stderr)
	var listing rexListingOutput
	require.NoError(t, json.Unmarshal([]byte(out), &listing))
	require.Len(t, listing.Sessions, 1)
	assert.Equal(t, "-session-dash", listing.Sessions[0].Label)
	assert.Len(t, listing.Sessions[0].Windows, 2)
	require.Len(t, listing.Terminals, 2)
	assert.NotNil(t, listing.Terminals[0].Statuses)

	// Close second window, then closing again returns exit status 3.
	out, stderr, err = run("rex", "close", "--json", "--session", first.SessionID, second.WindowID)
	require.NoError(t, err, stderr)
	var closed rexCloseOutput
	require.NoError(t, json.Unmarshal([]byte(out), &closed))
	assert.Equal(t, second.WindowID, closed.WindowID)

	_, _, err = run("rex", "close", "--session", first.SessionID, second.WindowID)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())

	// Close last window and verify windowless session remains in ls --json.
	_, stderr, err = run("rex", "close", "--session", first.SessionID, first.WindowID)
	require.NoError(t, err, stderr)
	out, stderr, err = run("rex", "ls", "--json")
	require.NoError(t, err, stderr)
	var emptyListing rexListingOutput
	require.NoError(t, json.Unmarshal([]byte(out), &emptyListing))
	require.Len(t, emptyListing.Sessions, 1)
	assert.Empty(t, emptyListing.Sessions[0].Windows)
	assert.Empty(t, emptyListing.Sessions[0].ActiveWindowID)
	assert.Empty(t, emptyListing.Terminals)

	// Kill session, then killing again returns exit status 3.
	out, stderr, err = run("rex", "kill", "--json", first.SessionID)
	require.NoError(t, err, stderr)
	var killed rexKillOutput
	require.NoError(t, json.Unmarshal([]byte(out), &killed))
	assert.Equal(t, first.SessionID, killed.SessionID)

	_, _, err = run("rex", "kill", first.SessionID)
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
}
