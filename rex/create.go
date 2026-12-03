package rex

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
)

// shellFlavor is the block flavor for the user's login shell.
const shellFlavor = "com.superlogical.terminal.shell"

// ErrCreateNotSent means the client could not open the control connection
// needed to submit the create request.
var ErrCreateNotSent = errors.New("create request was not sent to Rex")

// NewWindowOptions describes a new Rex window holding one shell.
type NewWindowOptions struct {
	// SessionID names the session to add the window to. Empty creates a
	// session for it.
	SessionID string
	// Label names the new session, or the new window when SessionID is
	// set. Empty lets Rex choose.
	Label string
	// BlockLabel names the shell independently of its window or session.
	BlockLabel string
	// Background keeps the current window focused when adding to a session.
	Background bool
	// Cwd is the shell's working directory, relative to this process's
	// directory unless absolute. A server reached at a network address
	// needs an absolute path on its own machine. Empty lets Rex choose.
	Cwd string
	// IdempotencyKey lets Rex replay a recent result for the same method and
	// caller. Use at most 128 bytes and a new key for each distinct request.
	IdempotencyKey string
}

// Created identifies a new window and its session.
type Created struct {
	SessionID string `json:"session_id"`
	WindowID  string `json:"window_id"`
	// BlockID identifies the shell when the server reports its block IDs.
	BlockID string `json:"block_id,omitempty"`
}

type createdWindow struct {
	WindowID string   `json:"window_id"`
	BlockIDs []string `json:"block_ids"`
}

func (w createdWindow) inSession(session string) Created {
	c := Created{SessionID: session, WindowID: w.WindowID}
	if len(w.BlockIDs) == 1 {
		c.BlockID = w.BlockIDs[0]
	}
	return c
}

// NewWindow creates a window with one shell in it, in a new session unless
// options name one. Adding a window focuses it unless Background is set. The control connection closes
// when this call returns. Keyed requests require Rex 1.0.1 (API revision 31).
func NewWindow(ctx context.Context, endpoint string, options NewWindowOptions) (Created, error) {
	revision := apiRevision
	if options.IdempotencyKey != "" {
		// At revision 12 even a current server silently ignores a retry key.
		revision = keyedCreateRevision
	}
	client, err := dialRevision(ctx, endpoint, revision)
	if err != nil {
		return Created{}, fmt.Errorf("%w: %w", ErrCreateNotSent, err)
	}
	defer client.Close()

	block := map[string]any{"flavor": shellFlavor}
	if options.BlockLabel != "" {
		block["label"] = options.BlockLabel
	}
	if cwd := options.Cwd; cwd != "" {
		switch {
		case client.network && !path.IsAbs(cwd):
			// Rex servers run on macOS and Linux, and this machine's
			// directory means nothing on another one.
			return Created{}, fmt.Errorf("the directory %q must be an absolute path on the Rex server's machine", cwd)
		case !client.network:
			// The server has its own working directory.
			abs, err := filepath.Abs(cwd)
			if err != nil {
				return Created{}, err
			}
			cwd = abs
		}
		block["options"] = map[string]any{"cwd": cwd}
	}
	layout := map[string]any{"block": block}

	if options.SessionID != "" {
		request := map[string]any{"session_id": options.SessionID, "layout": layout, "focus": !options.Background}
		if options.IdempotencyKey != "" {
			request["idempotency_key"] = options.IdempotencyKey
		}
		if options.Label != "" {
			request["window_label"] = options.Label
		}
		// Rex changes a session only for a connection attached to it.
		attach := map[string]string{"session_id": options.SessionID}
		if err := client.Call(ctx, "session.attach", attach, nil); err != nil {
			return Created{}, err
		}
		var reply createdWindow
		if err := client.Call(ctx, "session.new_window", request, &reply); err != nil {
			return Created{}, err
		}
		return reply.inSession(options.SessionID), nil
	}

	request := map[string]any{"initial_windows": []any{map[string]any{"layout": layout}}}
	if options.IdempotencyKey != "" {
		request["idempotency_key"] = options.IdempotencyKey
	}
	if options.Label != "" {
		request["label"] = options.Label
	}
	var reply struct {
		SessionID      string          `json:"session_id"`
		InitialWindows []createdWindow `json:"initial_windows"`
	}
	if err := client.Call(ctx, "session.create", request, &reply); err != nil {
		return Created{}, err
	}
	if len(reply.InitialWindows) != 1 {
		return Created{}, errors.New("session.create did not report the new window")
	}
	return reply.InitialWindows[0].inSession(reply.SessionID), nil
}
