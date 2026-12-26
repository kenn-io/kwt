package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"go.kenn.io/kwt/internal/tmux"
)

// RemovedSessions names the sessions of a worktree that no longer exists.
type RemovedSessions struct {
	Request Request
	// Protected is the private tmux session of an imported pull request, if any.
	Protected     Endpoint
	LiveEndpoints func(context.Context, Request) ([]Endpoint, error)
	Kill          func(context.Context, Endpoint, Request) error
	KillProtected func(context.Context, Endpoint, Request) error
}

// Stop stops every session that belongs to the removed worktree.
func (r RemovedSessions) Stop(ctx context.Context) error {
	var stopErr error
	stop := func(endpoint Endpoint, kill func(context.Context, Endpoint, Request) error) {
		if err := kill(ctx, endpoint, r.Request); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf(
				"stop tmux session %q: %w", endpoint.SessionName, err,
			))
		}
	}
	// Look for the other sessions first, so that ending the protected one
	// cannot change what is found.
	endpoints, err := r.LiveEndpoints(ctx, r.Request)
	if err != nil {
		stopErr = fmt.Errorf("inspect workspace tmux sessions: %w", err)
	}
	if strings.TrimSpace(r.Protected.SocketName) != "" && strings.TrimSpace(r.Protected.SessionName) != "" {
		stop(r.Protected, r.KillProtected)
	}
	for _, endpoint := range endpoints {
		stop(endpoint, r.Kill)
	}
	return stopErr
}

// KillProtected ends the private tmux session of an imported pull request when
// it still belongs to the requested worktree. names are environment variables
// that tmux must not receive.
func KillProtected(ctx context.Context, endpoint Endpoint, request Request, names []string) error {
	request.SessionName = endpoint.SessionName
	err := tmux.KillProtectedWorkspaceSessionsIfMatchingContext(
		ctx,
		endpoint.SocketName,
		names,
		os.Getenv("TMUX_TMPDIR"),
		request.Tmux(),
	)
	if errors.Is(err, exec.ErrNotFound) {
		return nil
	}
	return err
}
