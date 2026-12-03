package rex

import (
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
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	created, err := NewWindow(t.Context(), client, NewWindowOptions{Label: "work", Cwd: "/home/user-a/src", IdempotencyKey: "create-1"})

	require.NoError(t, err)
	assert.Equal(t, Created{SessionID: "session:new", WindowID: "window:new", BlockID: "block:1"}, created)
	assert.Equal(t, map[string]any{
		"label": "work", "idempotency_key": "create-1",
		"initial_windows": []any{map[string]any{"layout": map[string]any{"block": map[string]any{
			"flavor":  "com.superlogical.terminal.shell",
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
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()
	t.Chdir(t.TempDir())
	here, err := os.Getwd()
	require.NoError(t, err)

	_, err = NewWindow(t.Context(), client, NewWindowOptions{Cwd: "src"})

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
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	_, err = NewWindow(t.Context(), client, NewWindowOptions{Cwd: "/srv/project"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"initial_windows": []any{map[string]any{"layout": map[string]any{"block": map[string]any{
			"flavor":  "com.superlogical.terminal.shell",
			"options": map[string]any{"cwd": "/srv/project"},
		}}}},
	}, sentPayload(t, server, "session.create"))

	_, err = NewWindow(t.Context(), client, NewWindowOptions{Cwd: "src"})
	require.ErrorContains(t, err, "absolute path")
	assert.Len(t, server.callsTo("session.create"), 1, "a relative directory is not sent")
}

func TestNewWindowLetsRexNameTheSessionAndChooseTheDirectory(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.create", map[string]any{
		"session_id":      "session:new",
		"initial_windows": []map[string]any{{"window_id": "window:new", "revision": 1}},
	})
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	_, err = NewWindow(t.Context(), client, NewWindowOptions{})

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
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	created, err := NewWindow(t.Context(), client, NewWindowOptions{
		SessionID: "session:a", Label: "logs", Cwd: "/srv", IdempotencyKey: "add-window-1",
	})

	require.NoError(t, err)
	assert.Equal(t, Created{SessionID: "session:a", WindowID: "window:2", BlockID: "block:9"}, created)
	assert.Equal(t, map[string]any{
		"session_id":   "session:a",
		"window_label": "logs", "idempotency_key": "add-window-1",
		"focus": true,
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
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	_, err = NewWindow(t.Context(), client, NewWindowOptions{SessionID: "session:gone"})

	require.ErrorContains(t, err, "no such session")
}
