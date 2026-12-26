package tmuxrestore

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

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
// the server socketName, and drops the session from kwt's saved state. Killing
// a server's last session stops the server, which a later save cannot tell from
// a reboot, so without this the closed session would be offered for restore.
//
// The state is dropped first, because kwt can run inside the session and end
// with it, and comes back if kill fails. A problem with the saved state never
// stops the kill and is only reported to warn. Canceling ctx before the kill
// leaves the session running.
func KillAndForget(
	ctx context.Context,
	socketName string,
	inspect func() (kwttmux.SessionInstance, error),
	kill func() error,
	warn func(error),
) error {
	session, err := inspect()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// tmux names no such session when it had already ended.
		return kill()
	}
	var killErr error
	killed := false
	lockCtx, cancel := context.WithTimeout(ctx, sessionForgetLockWait)
	defer cancel()
	err = updateSessionFiles(lockCtx, socketName, func(f *Files) error {
		saved := *f
		if f.Live != nil {
			live := *f.Live
			live.Sessions = slices.Clone(live.Sessions)
			saved.Live = &live
		}
		saved.Restorable.Entries = slices.Clone(f.Restorable.Entries)
		saved.Restorable.Windows = maps.Clone(f.Restorable.Windows)

		f.Forget(ServerID{PID: session.ServerPID}, session.SessionID, session.Created)
		commitErr := f.Commit()
		killErr = kill()
		killed = true
		if killErr != nil {
			f.Live, f.Restorable = saved.Live, saved.Restorable
			return nil
		}
		return commitErr
	})
	if !killed {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		killErr = kill()
	}
	if killErr != nil {
		if killed && err != nil {
			return fmt.Errorf("%w; its saved state could not be put back: %w", killErr, err)
		}
		return killErr
	}
	if err != nil {
		warn(fmt.Errorf("the session was closed but kwt may still offer to restore it: %w", err))
	}
	return nil
}

// sessionForgetLockWait bounds how long closing a session waits for another kwt
// command that is using the saved state.
const sessionForgetLockWait = 10 * time.Second

func updateSessionFiles(ctx context.Context, socketName string, update func(*Files) error) error {
	store, err := DefaultStore()
	if err != nil {
		return err
	}
	socket, err := ServerSocket(cmp.Or(socketName, "default"))
	if err != nil {
		return err
	}
	return store.WithLock(ctx, socket, update)
}
