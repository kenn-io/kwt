package cmd

import (
	"bytes"
	"encoding/json"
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
	var renamed rexCLIReply
	require.NoError(t, json.Unmarshal([]byte(stdout), &renamed))
	assert.Equal(t, rexCLIReply{SessionID: "session:live", Label: "-dash-name"}, renamed)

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
	var renamed rexCLIReply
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
	var listing rexCLIListing
	require.NoError(t, json.Unmarshal([]byte(out), &listing))
	require.Len(t, listing.Sessions, 1)
	assert.Equal(t, "-session-dash", listing.Sessions[0].Label)
	assert.Len(t, listing.Sessions[0].Windows, 2)
	require.Len(t, listing.Terminals, 2)
	assert.NotNil(t, listing.Terminals[0].Statuses)

	// Close second window, then closing again returns exit status 3.
	out, stderr, err = run("rex", "close", "--json", "--session", first.SessionID, second.WindowID)
	require.NoError(t, err, stderr)
	var closed rexCLIReply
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
	var emptyListing rexCLIListing
	require.NoError(t, json.Unmarshal([]byte(out), &emptyListing))
	require.Len(t, emptyListing.Sessions, 1)
	assert.Empty(t, emptyListing.Sessions[0].Windows)
	assert.Empty(t, emptyListing.Sessions[0].ActiveWindowID)
	assert.Empty(t, emptyListing.Terminals)

	// Kill session, then killing again returns exit status 3.
	out, stderr, err = run("rex", "kill", "--json", first.SessionID)
	require.NoError(t, err, stderr)
	var killed rexCLIReply
	require.NoError(t, json.Unmarshal([]byte(out), &killed))
	assert.Equal(t, first.SessionID, killed.SessionID)

	_, _, err = run("rex", "kill", first.SessionID)
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
}

// rexCLIReply is the JSON of kwt rex rename, close, and kill.
type rexCLIReply struct {
	SessionID string `json:"session_id"`
	WindowID  string `json:"window_id"`
	Label     string `json:"label"`
}

// rexCLIListing is the JSON of kwt rex list.
type rexCLIListing struct {
	Sessions  []rex.Session  `json:"sessions"`
	Terminals []rex.Terminal `json:"terminals"`
}
