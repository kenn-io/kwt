package tmuxrestore

import (
	"cmp"
	"context"
	"fmt"
	"os"

	"go.kenn.io/kwt/internal/config"
	kwttmux "go.kenn.io/kwt/internal/tmux"
)

func DefaultStore() (Store, error) {
	home, err := config.EnsureHome()
	if err != nil {
		return Store{}, fmt.Errorf("resolve kwt home: %w", err)
	}
	return OpenStore(home), nil
}

// DefaultClaudeDir is Claude Code's directory, or empty when the home directory is
// unknown.
func DefaultClaudeDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return ClaudeDir(home, os.Getenv)
}

// ServerSocket returns the socket kwt saves for tmux -L name. kwt's own
// server lives under /tmp whatever TMUX_TMPDIR says.
func ServerSocket(name string) (Socket, error) {
	if name == kwttmux.KWTServerSocketName {
		return SocketIn("", name)
	}
	return NamedSocket(name)
}

func Forget(ctx context.Context, store Store, socket Socket, session kwttmux.SessionInstance) error {
	return store.WithLock(ctx, socket, func(f *Files) error {
		f.Forget(ServerID{PID: session.ServerPID}, session.SessionID, session.Created)
		return nil
	})
}

// KillAndForget runs kill, which ends the session inspect identifies on
// the server socketName, then drops the session from kwt's saved state. Killing a server's last session
// stops the server, which a later save cannot tell from a reboot, so without
// this the closed session would be offered for restore. The session is gone
// once kill succeeds, so a failure to forget it is only reported to warn.
func KillAndForget(
	ctx context.Context,
	socketName string,
	inspect func() (kwttmux.SessionInstance, error),
	kill func() error,
	warn func(error),
) error {
	session, inspectErr := inspect()
	if err := kill(); err != nil {
		return err
	}
	if inspectErr != nil {
		// tmux names no such session when it had already ended.
		return nil
	}
	store, err := DefaultStore()
	if err == nil {
		var socket Socket
		if socket, err = ServerSocket(cmp.Or(socketName, "default")); err == nil {
			err = Forget(ctx, store, socket, session)
		}
	}
	if err != nil {
		warn(fmt.Errorf("the session was closed but kwt may still offer to restore it: %w", err))
	}
	return nil
}
