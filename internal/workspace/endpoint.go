// Package workspace runs workspace terminals on the configured backend: tmux
// by default, or Herdr Core. Callers use its runtime-neutral endpoints; each
// backend translates them to its own addresses.
package workspace

import (
	"errors"

	"go.kenn.io/kwt/internal/herdrcore"
	"go.kenn.io/kwt/internal/tmux"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/pkg/models"
)

var (
	// ErrSessionChanged reports that establishment found a session other than
	// the one its caller required.
	ErrSessionChanged = errors.New("workspace session changed before establishment")
	// ErrNotLive reports that the expected workspace terminal is not running.
	ErrNotLive = errors.New("workspace is not live")
)

// Endpoint locates a workspace terminal. A tmux endpoint is a session on a
// socket. A Core endpoint is an immutable Core address and creation time, with
// the workspace identity needed to verify it again before use.
type Endpoint struct {
	Runtime     string // models.WorkspaceBackendHerdrCore for Core; empty for tmux
	SessionName string
	SocketName  string // tmux socket

	CoreSocket          string
	Address             string
	CreatedMS           int64
	WorkspacePath       string
	WorkspaceGeneration string
	Protected           bool
}

// IsCore reports whether the endpoint is a Herdr Core terminal.
func (e Endpoint) IsCore() bool { return e.Runtime == models.WorkspaceBackendHerdrCore }

// Tmux returns the tmux session address of a tmux endpoint.
func (e Endpoint) Tmux() tmux.SessionEndpoint {
	return tmux.SessionEndpoint{SessionName: e.SessionName, SocketName: e.SocketName}
}

// TmuxEndpoint wraps a tmux session address.
func TmuxEndpoint(endpoint tmux.SessionEndpoint) Endpoint {
	return Endpoint{SessionName: endpoint.SessionName, SocketName: endpoint.SocketName}
}

// AttachMode is the inventory attachment policy clients must follow.
func (e Endpoint) AttachMode() models.TmuxAttachMode {
	switch {
	case e.Protected:
		return models.TmuxAttachProtected
	case e.IsCore():
		return models.TmuxAttachNone
	default:
		return models.TmuxAttachDirect
	}
}

// KillCommandHint formats a manual command that stops the endpoint. A name with
// invisible characters cannot be shown and copied, so the command then offers
// the list of sessions instead.
func KillCommandHint(e Endpoint) string {
	hint, list := tmux.KillCommandHint(e.Tmux()), "kwt tmux kill"
	if e.IsCore() {
		hint, list = herdrcore.NewCore(e.CoreSocket, nil).Hint("kill", e.Address), "kwt herdr kill"
	}
	if utils.Printable(hint) != hint {
		return list
	}
	return hint
}

// Request identifies the workspace to resolve or establish. Directory
// workspaces omit the generation.
type Request struct {
	SessionName         string
	WorkspacePath       string
	WorkspaceGeneration string
	// ContainingGeneration is the guarded checkout around a directory
	// workspace. Core records it so removing that checkout finds the terminal.
	ContainingGeneration string
	// Protected selects a pull-request workspace's blank, credential-free shell.
	Protected bool
}

// Tmux returns the tmux form of the request.
func (r Request) Tmux() tmux.WorkspaceEndpointRequest {
	return tmux.WorkspaceEndpointRequest{SessionName: r.SessionName, WorkspacePath: r.WorkspacePath, WorkspaceGeneration: r.WorkspaceGeneration}
}

// Session pairs an endpoint with its observed liveness.
type Session struct {
	Endpoint Endpoint
	Live     bool
}

// Resolution is one best-effort inventory result. Err explains why only the
// intended offline endpoint is known; establish or attach must resolve again.
type Resolution struct {
	Session Session
	Err     error
}
