package rex

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sentPayload(t *testing.T, server *fakeServer, method string) map[string]any {
	t.Helper()
	calls := server.callsTo(method)
	require.Len(t, calls, 1)
	var sent map[string]any
	require.NoError(t, json.Unmarshal(calls[0], &sent))
	return sent
}

func TestNewWindowCreatesASessionWithAShell(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.create", map[string]any{
		"session_id": "session:new",
		"initial_windows": []map[string]any{
			{"window_id": "window:new", "block_ids": []string{"block:1"}, "revision": 1},
		},
	})

	created, err := NewWindow(t.Context(), server.endpoint, NewWindowOptions{Label: "work", BlockLabel: "build", Cwd: "/home/user-a/src", IdempotencyKey: "create-1"})

	require.NoError(t, err)
	assert.Equal(t, Created{SessionID: "session:new", WindowID: "window:new", BlockID: "block:1"}, created)
	assert.Equal(t, map[string]any{
		"label": "work", "idempotency_key": "create-1",
		"initial_windows": []any{map[string]any{"layout": map[string]any{"block": map[string]any{
			"flavor": "com.superlogical.terminal.shell", "label": "build",
			"options": map[string]any{"cwd": "/home/user-a/src"},
		}}}},
	}, sentPayload(t, server, "session.create"))
}

func TestNewWindowStartsARelativeDirectoryFromHere(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.create", map[string]any{
		"session_id":      "session:new",
		"initial_windows": []map[string]any{{"window_id": "window:new", "revision": 1}},
	})
	t.Chdir(t.TempDir())
	here, err := os.Getwd()
	require.NoError(t, err)

	_, err = NewWindow(t.Context(), server.endpoint, NewWindowOptions{Cwd: "src"})

	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"initial_windows": []any{map[string]any{"layout": map[string]any{"block": map[string]any{
			"flavor":  "com.superlogical.terminal.shell",
			"options": map[string]any{"cwd": filepath.Join(here, "src")},
		}}}},
	}, sentPayload(t, server, "session.create"))
}

// A server at a network address may run on another machine, so kwt sends its
// directory as given instead of resolving it here, where Windows would add a
// drive letter.
func TestNewWindowSendsANetworkServerItsOwnDirectory(t *testing.T) {
	server := newFakeNetworkServer(t)
	server.answerValue("session.create", map[string]any{
		"session_id":      "session:new",
		"initial_windows": []map[string]any{{"window_id": "window:new", "revision": 1}},
	})

	_, err := NewWindow(t.Context(), server.endpoint, NewWindowOptions{Cwd: "/srv/project"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"initial_windows": []any{map[string]any{"layout": map[string]any{"block": map[string]any{
			"flavor":  "com.superlogical.terminal.shell",
			"options": map[string]any{"cwd": "/srv/project"},
		}}}},
	}, sentPayload(t, server, "session.create"))

	_, err = NewWindow(t.Context(), server.endpoint, NewWindowOptions{Cwd: "src"})
	require.ErrorContains(t, err, "absolute path")
	assert.Len(t, server.callsTo("session.create"), 1, "a relative directory is not sent")
}

func TestNewWindowLetsRexNameTheSessionAndChooseTheDirectory(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.create", map[string]any{
		"session_id":      "session:new",
		"initial_windows": []map[string]any{{"window_id": "window:new", "revision": 1}},
	})

	_, err := NewWindow(t.Context(), server.endpoint, NewWindowOptions{})

	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"initial_windows": []any{map[string]any{"layout": map[string]any{"block": map[string]any{
			"flavor": "com.superlogical.terminal.shell",
		}}}},
	}, sentPayload(t, server, "session.create"))
}

func TestNewWindowAddsAWindowToASession(t *testing.T) {
	server := newFakeServer(t)
	// Rex adds a window only for a connection attached to its session.
	attached := false
	server.answer("session.attach", func(p json.RawMessage) (any, *Error) {
		attached = string(p) == `{"session_id":"session:a"}`
		return map[string]any{}, nil
	})
	server.answer("session.new_window", func(json.RawMessage) (any, *Error) {
		if !attached {
			return nil, &Error{Code: "conflict", Message: "stream is not attached to session"}
		}
		return map[string]any{"window_id": "window:2", "block_ids": []string{"block:9"}, "revision": 4}, nil
	})

	created, err := NewWindow(t.Context(), server.endpoint, NewWindowOptions{
		SessionID: "session:a", Label: "logs", Background: true, Cwd: "/srv", IdempotencyKey: "add-window-1",
	})

	require.NoError(t, err)
	assert.Equal(t, Created{SessionID: "session:a", WindowID: "window:2", BlockID: "block:9"}, created)
	assert.Equal(t, map[string]any{
		"session_id":   "session:a",
		"window_label": "logs", "idempotency_key": "add-window-1",
		"focus": false,
		"layout": map[string]any{"block": map[string]any{
			"flavor":  "com.superlogical.terminal.shell",
			"options": map[string]any{"cwd": "/srv"},
		}},
	}, sentPayload(t, server, "session.new_window"))
}

func TestNewWindowReportsRexRefusing(t *testing.T) {
	server := newFakeServer(t)
	server.answer("session.attach", func(json.RawMessage) (any, *Error) {
		return nil, &Error{Code: "not_found", Message: "no such session"}
	})

	_, err := NewWindow(t.Context(), server.endpoint, NewWindowOptions{SessionID: "session:gone"})

	require.ErrorContains(t, err, "no such session")
}

// KWT_TEST_REX_SOCKET must name a disposable server on the test host.
func TestLiveKeyedCreateReplaysAcrossConnections(t *testing.T) {
	socket := os.Getenv("KWT_TEST_REX_SOCKET")
	if socket == "" {
		t.Skip("requires a disposable Rex server")
	}
	endpoint := "unix://" + socket
	opts := NewWindowOptions{IdempotencyKey: rand.Text()}
	first, err := NewWindow(t.Context(), endpoint, opts)
	require.NoError(t, err)
	require.NotEmpty(t, first.SessionID)
	c, err := Dial(t.Context(), endpoint)
	require.NoError(t, err)
	defer c.Close()
	params := map[string]string{"session_id": first.SessionID}
	require.NoError(t, c.Call(t.Context(), "session.attach", params, nil))
	defer func() { assert.NoError(t, c.Call(t.Context(), "session.destroy", params, nil)) }()
	again, err := NewWindow(t.Context(), endpoint, opts)
	require.NoError(t, err)
	require.Equal(t, first, again)
	opts = NewWindowOptions{SessionID: first.SessionID, IdempotencyKey: rand.Text()}
	window, err := NewWindow(t.Context(), endpoint, opts)
	require.NoError(t, err)
	require.NotEqual(t, first.BlockID, window.BlockID)
	again, err = NewWindow(t.Context(), endpoint, opts)
	require.NoError(t, err)
	require.Equal(t, window, again)
}

func TestOlderServerCannotSilentlyIgnoreCreateKey(t *testing.T) {
	server := newFakeServer(t)
	server.maxAPIRevision = 12
	server.answerValue("session.create", map[string]any{"session_id": "s", "initial_windows": []map[string]any{{"window_id": "w"}}})
	_, err := NewWindow(t.Context(), server.endpoint, NewWindowOptions{IdempotencyKey: "retry-1"})
	require.ErrorIs(t, err, ErrCreateNotSent)
	require.ErrorContains(t, err, "revision")
	require.Empty(t, server.callsTo("session.create"))
	_, err = NewWindow(t.Context(), server.endpoint, NewWindowOptions{})
	require.NoError(t, err)
}
