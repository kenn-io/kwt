package rex

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func startSessionControl(t *testing.T, server *fakeServer, sessionID string) *controlRun {
	t.Helper()
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	run := &controlRun{t: t, in: inWriter, lines: make(chan map[string]any, 64), done: make(chan error, 1)}
	go func() {
		err := ControlSession(t.Context(), client, sessionID, inReader, outWriter)
		_ = outWriter.Close()
		run.done <- err
	}()
	go func() {
		scanner := bufio.NewScanner(outReader)
		scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
		for scanner.Scan() {
			var line map[string]any
			if json.Unmarshal(scanner.Bytes(), &line) != nil {
				line = map[string]any{"type": "unparsable", "text": scanner.Text()}
			}
			run.lines <- line
		}
		close(run.lines)
	}()
	t.Cleanup(func() { _ = inWriter.Close() })
	return run
}

func TestInventoryListsWindowlessSessionsAndStatuses(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.list", map[string]any{"sessions": []any{
		map[string]any{"session_id": "session:a", "label": "work"},
		map[string]any{"session_id": "session:empty", "label": "scratch"},
	}})
	server.answer("session.attach", func(p json.RawMessage) (any, *Error) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(p, &req)
		if req.SessionID == "session:empty" {
			// GA Rex omits windows and active_window_id when windowless.
			return map[string]any{"view": map[string]any{
				"session_id": "session:empty",
				"label":      "scratch",
				"revision":   0,
			}}, nil
		}
		return map[string]any{"view": map[string]any{
			"session_id":       "session:a",
			"label":            "work",
			"active_window_id": "window:2",
			"revision":         3,
			"windows": []any{
				window("window:1", "code", "block:1", block("block:1", terminalCreator, "shell")),
				window("window:2", "tests", "block:2", block("block:2", terminalCreator, "shell")),
			},
		}}, nil
	})
	server.answer("com.superlogical.terminal.program_status", func(p json.RawMessage) (any, *Error) {
		if strings.Contains(string(p), "block:1") {
			return map[string]any{"records": []any{
				map[string]any{
					"state":         "idle",
					"app":           "shell",
					"effective_app": "shell",
					"updated_at":    "2026-12-03T16:38:41.437729-06:00",
				},
				map[string]any{
					"id":            "kwt",
					"state":         "blocked",
					"kind":          "permission",
					"app":           "claude",
					"effective_app": "claude",
					"title":         "Claude",
					"msg":           "Approve tool?",
					"updated_at":    "2026-12-03T16:38:42.428-06:00",
				},
			}}, nil
		}
		// Supported and empty: must serialize as {} rather than omitted.
		return map[string]any{"records": []any{}}, nil
	})

	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	inv, err := client.Inventory(t.Context())
	require.NoError(t, err)
	require.Len(t, inv.Sessions, 2)
	assert.Equal(t, Session{
		SessionID:      "session:a",
		Label:          "work",
		ActiveWindowID: "window:2",
		Windows: []SessionWindow{
			{WindowID: "window:1", Label: "code", Index: 1, FocusedBlockID: "block:1"},
			{WindowID: "window:2", Label: "tests", Index: 2, FocusedBlockID: "block:2"},
		},
	}, inv.Sessions[0])
	assert.Equal(t, Session{
		SessionID: "session:empty",
		Label:     "scratch",
		Windows:   []SessionWindow{},
	}, inv.Sessions[1])

	raw, err := json.Marshal(inv)
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	sessionsJSON := decoded["sessions"].([]any)
	emptySess := sessionsJSON[1].(map[string]any)
	assert.Equal(t, []any{}, emptySess["windows"], "windowless sessions marshal empty array, not null")
	_, hasActive := emptySess["active_window_id"]
	assert.False(t, hasActive)

	termsJSON := decoded["terminals"].([]any)
	require.Len(t, termsJSON, 2)
	firstStatuses := termsJSON[0].(map[string]any)["statuses"].(map[string]any)
	assert.Equal(t, "idle", firstStatuses[""].(map[string]any)["state"])
	assert.Equal(t, "permission", firstStatuses["kwt"].(map[string]any)["kind"])
	assert.Equal(t, "2026-12-03T16:38:42.428-06:00", firstStatuses["kwt"].(map[string]any)["updated_at"])

	secondTerm := termsJSON[1].(map[string]any)
	secondStatuses, present := secondTerm["statuses"]
	require.True(t, present, "empty program_status reply must still emit statuses:{}")
	assert.Equal(t, map[string]any{}, secondStatuses)
}

func TestInventoryOmitsStatusesWhenServerLacksProgramStatus(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.list", map[string]any{"sessions": []any{
		map[string]any{"session_id": "session:a", "label": "work"},
	}})
	server.answerValue("session.attach", view("session:a", "work",
		window("window:1", "code", "block:1", block("block:1", terminalCreator, "shell"))))

	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	inv, err := client.Inventory(t.Context())
	require.NoError(t, err)
	require.Len(t, inv.Terminals, 1)
	assert.Nil(t, inv.Terminals[0].Statuses)

	raw, err := json.Marshal(inv.Terminals[0])
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"statuses"`)
}

func TestTerminalLookupForAttachSkipsProgramStatus(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.list", map[string]any{"sessions": []any{
		map[string]any{"session_id": "session:a", "label": "work"},
	}})
	server.answerValue("session.attach", view("session:a", "work",
		window("window:1", "code", "block:1", block("block:1", terminalCreator, "shell"))))

	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	found, err := client.Terminal(t.Context(), "block:1")
	require.NoError(t, err)
	assert.Equal(t, "session:a", found.SessionID)
	assert.Empty(t, server.callsTo("com.superlogical.terminal.program_status"))
}

func TestControlSessionDescribesAllWindowsAndStatusesAndRefreshesOnStatusEvents(t *testing.T) {
	server := newFakeServer(t)
	server.answer("session.attach", func(p json.RawMessage) (any, *Error) {
		return map[string]any{"view": map[string]any{
			"session_id":       "session:a",
			"label":            "work",
			"active_window_id": "window:1",
			"revision":         2,
			"windows": []any{
				window("window:1", "Window 11111111", "block:1", block("block:1", terminalCreator, "shell")),
				window("window:2", "Window 22222222", "block:2", block("block:2", terminalCreator, "agent")),
			},
		}}, nil
	})
	server.answer("session.view", func(json.RawMessage) (any, *Error) {
		return map[string]any{
			"session_id":       "session:a",
			"label":            "work",
			"active_window_id": "window:1",
			"revision":         2,
			"windows": []any{
				window("window:1", "Window 11111111", "block:1", block("block:1", terminalCreator, "shell")),
				window("window:2", "Window 22222222", "block:2", block("block:2", terminalCreator, "agent")),
			},
		}, nil
	})
	server.answer("com.superlogical.terminal.program_status", func(p json.RawMessage) (any, *Error) {
		if strings.Contains(string(p), "block:2") {
			return map[string]any{"records": []any{
				map[string]any{"id": "kwt", "state": "working", "app": "claude", "updated_at": "2026-12-03T16:38:42Z"},
			}}, nil
		}
		return map[string]any{"records": []any{}}, nil
	})

	run := startSessionControl(t, server, "session:a")
	first := run.next()
	assert.Equal(t, "view", first["type"])
	terms := first["terminals"].(map[string]any)
	require.Contains(t, terms, "block:1")
	require.Contains(t, terms, "block:2")
	assert.Equal(t, map[string]any{}, terms["block:1"].(map[string]any)["statuses"])
	block2Statuses := terms["block:2"].(map[string]any)["statuses"].(map[string]any)
	assert.Equal(t, "working", block2Statuses["kwt"].(map[string]any)["state"])

	// Both program_status_changed and program_status_removed trigger re-reads.
	for _, name := range []string{"program_status_changed", "program_status_removed"} {
		server.push("session:a", map[string]any{"type": "block_event", "payload": map[string]any{
			"block_id": "block:2", "creator_name": terminalCreator, "name": name, "payload": map[string]any{},
		}})
		assert.Equal(t, "view", run.next()["type"], name)
	}
	assert.Empty(t, server.callsTo("session.focus_window"), "opening session control must not change focus")
}

func TestControlSessionAllowlistAndExplicitCloseWindowValidation(t *testing.T) {
	server := newFakeServer(t)
	server.answer("session.attach", func(json.RawMessage) (any, *Error) {
		return map[string]any{"view": map[string]any{
			"session_id": "session:a", "label": "work", "revision": 1,
		}}, nil
	})
	server.answer("session.new_window", func(p json.RawMessage) (any, *Error) {
		var req struct {
			Layout map[string]any `json:"layout"`
		}
		if err := json.Unmarshal(p, &req); err != nil || len(req.Layout) == 0 {
			return nil, &Error{Code: "bad_request", Message: "missing layout"}
		}
		return map[string]any{"revision": 2}, nil
	})
	for _, method := range []string{
		"session.focus_window",
		"session.focus_next_window",
		"session.focus_previous_window",
		"session.close_window",
		"session.set_window_label",
		"session.set_label",
	} {
		server.answerValue(method, map[string]any{"revision": 2})
	}
	run := startSessionControl(t, server, "session:a")
	initial := run.next()
	assert.Equal(t, "view", initial["type"])
	assert.Equal(t, map[string]any{}, initial["terminals"])

	// Allowed session methods succeed.
	run.send(`{"id":1,"method":"session.focus_window","params":{"window_id":"window:2"}}`)
	assert.Nil(t, run.next()["error"])
	run.send(`{"id":2,"method":"session.focus_next_window","params":{"wrap":true}}`)
	assert.Nil(t, run.next()["error"])
	run.send(`{"id":3,"method":"session.focus_previous_window","params":{"wrap":true}}`)
	assert.Nil(t, run.next()["error"])
	run.send(`{"id":4,"method":"session.new_window","params":{"focus":true,"layout":{"block":{"flavor":"com.superlogical.terminal.shell"}}}}`)
	assert.Nil(t, run.next()["error"])
	run.send(`{"id":5,"method":"session.set_window_label","params":{"window_id":"window:2","label":"logs"}}`)
	assert.Nil(t, run.next()["error"])
	run.send(`{"id":6,"method":"session.set_label","params":{"label":"backend"}}`)
	assert.Nil(t, run.next()["error"])
	run.send(`{"id":7,"method":"session.close_window","params":{"window_id":"window:2"}}`)
	assert.Nil(t, run.next()["error"])

	// session.close_window without an explicit valid window_id is refused before reaching Rex.
	run.send(`{"id":8,"method":"session.close_window","params":{}}`)
	missingID := run.next()
	assert.Equal(t, "bad_request", missingID["error"].(map[string]any)["code"])
	run.send(`{"id":9,"method":"session.close_window","params":{"window_id":"not-a-window"}}`)
	badID := run.next()
	assert.Equal(t, "bad_request", badID["error"].(map[string]any)["code"])
	assert.Len(t, server.callsTo("session.close_window"), 1)

	// session.destroy stays refused on the control channel.
	run.send(`{"id":10,"method":"session.destroy","params":{}}`)
	assert.Equal(t, "method_not_allowed", run.next()["error"].(map[string]any)["code"])
	assert.Empty(t, server.callsTo("session.destroy"))
}

func TestWindowControlStillRejectsSessionLifecycleMethods(t *testing.T) {
	server := layoutServer(t)
	run := startControl(t, server, "window:1")
	run.next()

	for i, method := range []string{"session.focus_window", "session.close_window", "session.set_label", "session.destroy"} {
		run.send(`{"id":` + string(rune('1'+i)) + `,"method":"` + method + `","params":{"window_id":"window:1"}}`)
		reply := run.next()
		assert.Equal(t, "method_not_allowed", reply["error"].(map[string]any)["code"], method)
	}
}

func TestLifecycleOneShotVerbsAttachAndMutateAndMapNotFound(t *testing.T) {
	server := layoutServer(t)
	sessionLabel := "work"
	windowLabel := "editor"
	server.answer("session.set_label", func(p json.RawMessage) (any, *Error) {
		var req struct {
			Label string `json:"label"`
		}
		_ = json.Unmarshal(p, &req)
		trimmed := strings.TrimSpace(req.Label)
		if trimmed == "" {
			sessionLabel = "quiet-meadow"
		} else {
			sessionLabel = trimmed
		}
		return map[string]any{"revision": 5}, nil
	})
	server.answer("session.set_window_label", func(p json.RawMessage) (any, *Error) {
		var req struct {
			Label string `json:"label"`
		}
		_ = json.Unmarshal(p, &req)
		trimmed := strings.TrimSpace(req.Label)
		if trimmed == "" {
			windowLabel = "Window 00000001"
		} else {
			windowLabel = trimmed
		}
		return map[string]any{"revision": 6}, nil
	})
	server.answer("session.view", func(json.RawMessage) (any, *Error) {
		return map[string]any{
			"session_id": "session:a",
			"label":      sessionLabel,
			"windows": []map[string]any{
				{"window_id": "window:1", "label": windowLabel},
			},
		}, nil
	})
	server.answerValue("session.close_window", map[string]any{"revision": 7})
	server.answer("session.destroy", func(p json.RawMessage) (any, *Error) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(p, &req)
		if req.SessionID == "session:missing" {
			return nil, &Error{Code: "session_not_found", Message: "missing"}
		}
		return map[string]any{}, nil
	})
	origAttach := server.answers["session.attach"]
	server.answer("session.attach", func(p json.RawMessage) (any, *Error) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(p, &req)
		if req.SessionID == "session:missing" {
			return nil, &Error{Code: "session_not_found", Message: "missing"}
		}
		return origAttach(p)
	})

	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	effective, err := RenameSession(t.Context(), client, "session:a", "  new-name  ")
	require.NoError(t, err)
	assert.Equal(t, "new-name", effective)
	assert.Len(t, server.callsTo("session.set_label"), 1)

	effective, err = RenameSession(t.Context(), client, "session:a", "")
	require.NoError(t, err)
	assert.Equal(t, "quiet-meadow", effective)

	sid, winEffective, err := RenameWindow(t.Context(), client, "", "window:1", "  editor2  ")
	require.NoError(t, err)
	assert.Equal(t, "session:a", sid)
	assert.Equal(t, "editor2", winEffective)
	assert.Len(t, server.callsTo("session.set_window_label"), 1)

	sid, err = CloseWindow(t.Context(), client, "session:a", "window:1")
	require.NoError(t, err)
	assert.Equal(t, "session:a", sid)
	calls := server.callsTo("session.close_window")
	require.Len(t, calls, 1)
	assert.Contains(t, string(calls[0]), `"window_id":"window:1"`)

	require.NoError(t, KillSession(t.Context(), client, "session:a"))
	assert.Len(t, server.callsTo("session.destroy"), 1)

	err = KillSession(t.Context(), client, "session:missing")
	require.ErrorIs(t, err, ErrSessionNotFound)

	_, err = CloseWindow(t.Context(), client, "", "window:404")
	require.ErrorIs(t, err, ErrWindowNotFound)
}

func TestInventorySkipsSessionWhenDetachReportsNotFound(t *testing.T) {
	server := newFakeServer(t)
	server.answerValue("session.list", map[string]any{
		"sessions": []map[string]any{
			{"session_id": "session:vanished-empty"},
			{"session_id": "session:vanished-with-pane"},
			{"session_id": "session:kept"},
		},
	})
	server.answer("session.attach", func(p json.RawMessage) (any, *Error) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(p, &req)
		switch req.SessionID {
		case "session:vanished-empty":
			return map[string]any{"view": map[string]any{"session_id": "session:vanished-empty", "label": "empty"}}, nil
		case "session:vanished-with-pane":
			return map[string]any{"view": map[string]any{
				"session_id": "session:vanished-with-pane",
				"label":      "gone",
				"windows": []map[string]any{{
					"window_id": "window:gone",
					"label":     "w",
					"layers": []map[string]any{{
						"blocks": []map[string]any{{
							"block_id": "block:gone", "creator_name": terminalCreator, "label": "shell",
						}},
					}},
				}},
			}}, nil
		default:
			return map[string]any{"view": map[string]any{"session_id": "session:kept", "label": "kept"}}, nil
		}
	})
	server.answerValue(terminalCreator+".program_status", map[string]any{"records": []any{}})
	server.answer("session.detach", func(p json.RawMessage) (any, *Error) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(p, &req)
		if req.SessionID != "session:kept" {
			return nil, &Error{Code: "session_not_found", Message: "already gone"}
		}
		return map[string]any{}, nil
	})

	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	inv, err := client.Inventory(t.Context())
	require.NoError(t, err)
	require.Len(t, inv.Sessions, 1)
	assert.Equal(t, "session:kept", inv.Sessions[0].SessionID)
	assert.Empty(t, inv.Terminals)
}

func TestControlSessionInitialReadSessionNotFoundEmitsEnded(t *testing.T) {
	server := newFakeServer(t)
	server.answer("session.attach", func(json.RawMessage) (any, *Error) {
		return map[string]any{"view": map[string]any{
			"session_id": "session:a",
			"label":      "work",
			"revision":   1,
			"windows": []map[string]any{{
				"window_id": "window:1",
				"label":     "main",
				"layers": []map[string]any{{
					"blocks": []map[string]any{{
						"block_id": "block:1", "creator_name": terminalCreator, "label": "shell",
					}},
				}},
			}},
		}}, nil
	})
	server.answer(terminalCreator+".program_status", func(json.RawMessage) (any, *Error) {
		return nil, &Error{Code: "session_not_found", Message: "destroyed mid-snapshot"}
	})

	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	var out strings.Builder
	err = ControlSession(t.Context(), client, "session:a", strings.NewReader(""), &out)
	require.NoError(t, err)
	assert.Equal(t, "{\"type\":\"ended\"}\n", out.String())
}

func TestLifecycleVerbsRefuseMalformedIDsBeforeCallingRex(t *testing.T) {
	server := layoutServer(t)
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	// Rex closes the active window when window_id is left out, so an empty
	// or malformed ID must never reach it.
	_, err = CloseWindow(t.Context(), client, "session:a", "")
	require.ErrorContains(t, err, "is not a Rex window ID")
	_, err = CloseWindow(t.Context(), client, "bad", "window:1")
	require.ErrorContains(t, err, "is not a Rex session ID")
	_, _, err = RenameWindow(t.Context(), client, "session:a", "", "name")
	require.ErrorContains(t, err, "is not a Rex window ID")
	_, err = RenameSession(t.Context(), client, "", "name")
	require.ErrorContains(t, err, "is not a Rex session ID")
	require.ErrorContains(t, KillSession(t.Context(), client, "window:1"), "is not a Rex session ID")
	require.ErrorContains(
		t,
		ControlSession(t.Context(), client, "", strings.NewReader(""), io.Discard),
		"is not a Rex session ID",
	)

	for _, method := range []string{
		"session.attach", "session.close_window", "session.set_window_label",
		"session.set_label", "session.destroy",
	} {
		assert.Empty(t, server.callsTo(method), method)
	}
}

func TestKillSessionKeepsADefiniteRefusalDefinite(t *testing.T) {
	server := newFakeServer(t)
	server.answer("session.attach", func(json.RawMessage) (any, *Error) {
		return map[string]any{"view": map[string]any{"session_id": "session:a"}}, nil
	})
	server.answer("session.destroy", func(json.RawMessage) (any, *Error) {
		return nil, &Error{Code: "conflict", Message: "the session is busy"}
	})
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	err = KillSession(t.Context(), client, "session:a")
	require.Error(t, err)
	assert.True(t, IsCode(err, "conflict"))
	assert.NotErrorIs(t, err, ErrKillOutcomeUncertain)
}

func TestKillSessionThatNeverSentDestroyIsNotUncertain(t *testing.T) {
	server := newFakeServer(t)
	server.answer("session.attach", func(json.RawMessage) (any, *Error) {
		server.dropControls()
		return nil, nil
	})
	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	err = KillSession(t.Context(), client, "session:a")
	require.ErrorIs(t, err, ErrDisconnected)
	assert.NotErrorIs(t, err, ErrKillOutcomeUncertain)
	assert.Empty(t, server.callsTo("session.destroy"))
}

func TestKillSessionDisconnectAfterDispatchReturnsUncertain(t *testing.T) {
	server := newFakeServer(t)
	server.answer("session.attach", func(json.RawMessage) (any, *Error) {
		return map[string]any{"view": map[string]any{"session_id": "session:a"}}, nil
	})
	server.answer("session.destroy", func(json.RawMessage) (any, *Error) {
		server.dropControls()
		return nil, nil
	})

	client, err := Dial(t.Context(), server.endpoint)
	require.NoError(t, err)
	defer client.Close()

	err = KillSession(t.Context(), client, "session:a")
	require.ErrorIs(t, err, ErrKillOutcomeUncertain)
	require.ErrorIs(t, err, ErrDisconnected)
}

func TestGARexContractLive(t *testing.T) {
	rexBin := os.Getenv("KWT_TEST_REX_BINARY")
	if rexBin == "" {
		if os.Getenv("KWT_TEST_REX_REQUIRED") == "1" {
			t.Fatal("KWT_TEST_REX_REQUIRED=1 but KWT_TEST_REX_BINARY is unset")
		}
		t.Skip("set KWT_TEST_REX_BINARY to run against a real Rex server")
	}
	dir, err := os.MkdirTemp("", "kwt-rex-ga-")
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

	// Create a session with an OSC 7501 status and a second windowless session.
	cmd := exec.CommandContext(t.Context(), rexBin, "-S", endpoint, "--autostart=false",
		"new", "alpha", "--shell=none", "--", "/bin/sh", "-c",
		`printf '\033]7501;state=idle:app=shell\033\\\033]7501;id=kwt:state=blocked:kind=permission:app=claude\033\\'; sleep 30`,
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	cmdEmpty := exec.CommandContext(t.Context(), rexBin, "-S", endpoint, "--autostart=false",
		"api", "call", "session.create", `{"label":"empty"}`,
	)
	outEmpty, err := cmdEmpty.CombinedOutput()
	require.NoError(t, err, string(outEmpty))

	client, err := Dial(t.Context(), endpoint)
	require.NoError(t, err)
	defer client.Close()

	var inv Inventory
	require.Eventually(t, func() bool {
		var invErr error
		inv, invErr = client.Inventory(t.Context())
		if invErr != nil || len(inv.Terminals) != 1 || inv.Terminals[0].Statuses == nil {
			return false
		}
		_, ok := inv.Terminals[0].Statuses["kwt"]
		return ok
	}, 5*time.Second, 50*time.Millisecond)

	require.Len(t, inv.Sessions, 2)
	var alphaID, alphaWinID, emptyID string
	for _, s := range inv.Sessions {
		switch s.Label {
		case "alpha":
			alphaID = s.SessionID
			require.Len(t, s.Windows, 1)
			alphaWinID = s.Windows[0].WindowID
		case "empty":
			emptyID = s.SessionID
			assert.Empty(t, s.Windows)
		}
	}
	require.NotEmpty(t, alphaID)
	require.NotEmpty(t, emptyID)

	st := inv.Terminals[0].Statuses
	assert.Equal(t, "idle", st[""].State)
	assert.Equal(t, "blocked", st["kwt"].State)
	assert.Equal(t, "permission", st["kwt"].Kind)
	assert.NotEmpty(t, st["kwt"].UpdatedAt)

	effectiveSessionLabel, err := RenameSession(t.Context(), client, alphaID, "  alpha-2  ")
	require.NoError(t, err)
	assert.Equal(t, "alpha-2", effectiveSessionLabel)
	_, effectiveWindowLabel, err := RenameWindow(t.Context(), client, alphaID, alphaWinID, "  main-tab  ")
	require.NoError(t, err)
	assert.Equal(t, "main-tab", effectiveWindowLabel)
	_, err = CloseWindow(t.Context(), client, alphaID, alphaWinID)
	require.NoError(t, err)

	invAfterClose, err := client.Inventory(t.Context())
	require.NoError(t, err)
	assert.Empty(t, invAfterClose.Terminals)
	var foundAlpha bool
	for _, s := range invAfterClose.Sessions {
		if s.SessionID == alphaID {
			foundAlpha = true
			assert.Equal(t, "alpha-2", s.Label)
			assert.Empty(t, s.Windows)
		}
	}
	assert.True(t, foundAlpha)

	// Drive session.new_window over ControlSession from the windowless session
	// against real GA Rex to verify the full shell layout contract.
	ctrlClient, err := Dial(t.Context(), endpoint)
	require.NoError(t, err)
	defer ctrlClient.Close()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctrlDone := make(chan error, 1)
	go func() {
		defer outW.Close()
		ctrlDone <- ControlSession(t.Context(), ctrlClient, alphaID, inR, outW)
	}()
	dec := json.NewDecoder(outR)
	var msg map[string]any
	require.NoError(t, dec.Decode(&msg))
	assert.Equal(t, "view", msg["type"])

	newWinReq, err := json.Marshal(map[string]any{
		"id":     1,
		"method": "session.new_window",
		"params": map[string]any{
			"focus": true,
			"layout": map[string]any{
				"block": map[string]any{
					"flavor":  "com.superlogical.terminal.shell",
					"options": map[string]any{"cwd": dir},
				},
			},
		},
	})
	require.NoError(t, err)
	_, err = io.WriteString(inW, string(newWinReq)+"\n")
	require.NoError(t, err)
	var sawReply, sawNewWindow bool
	for !sawReply || !sawNewWindow {
		var next map[string]any
		require.NoError(t, dec.Decode(&next))
		switch next["type"] {
		case "reply":
			assert.Nil(t, next["error"])
			sawReply = true
		case "view":
			viewMap := next["view"].(map[string]any)
			if wins, ok := viewMap["windows"].([]any); ok && len(wins) == 1 {
				sawNewWindow = true
			}
		}
	}
	require.NoError(t, inW.Close())
	require.NoError(t, <-ctrlDone)

	require.NoError(t, KillSession(t.Context(), client, alphaID))
	require.ErrorIs(t, KillSession(t.Context(), client, alphaID), ErrSessionNotFound)
	require.NoError(t, KillSession(t.Context(), client, emptyID))
}
