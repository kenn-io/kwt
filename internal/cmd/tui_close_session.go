package cmd

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/tmux"
	dashboard "go.kenn.io/kwt/internal/tui"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
)

type sessionPanesFunc func(context.Context, workspaceRuntime.Endpoint) (tmux.SessionPanes, error)

func (b *tuiBackend) setSessionPanes(read sessionPanesFunc) { b.sessionPanes.Store(&read) }

// sessionExitWait bounds how long a deletion waits for the processes of the
// session it closed. An agent can need a few seconds to save its conversation.
const sessionExitWait = 10 * time.Second

// closesWithDeletion reports whether deleting row may close its session. An
// imported pull request's session runs on its own server, and a Core workspace
// has no tmux panes to compare with the processes in the worktree.
func closesWithDeletion(row dashboard.Row) bool {
	return row.SessionLive && row.Entry != nil && !row.Entry.Protected && !row.Endpoint.IsCore()
}

func (b *tuiBackend) DescribeDeletion(ctx context.Context, row dashboard.Row) dashboard.SessionDeletion {
	if !closesWithDeletion(row) {
		return dashboard.SessionDeletion{}
	}
	panes, err := (*b.sessionPanes.Load())(ctx, row.Endpoint)
	if err != nil {
		// The deletion looks again and keeps a session that it cannot read.
		return dashboard.SessionDeletion{Closes: true}
	}
	return dashboard.SessionDeletion{
		Closes: !panes.HoldsCaller, HoldsDashboard: panes.HoldsCaller, WorkingAgent: panes.WorkingAgent,
	}
}

// closeBlockingSession closes the worktree's own session if the deletion's
// question said so and only that session's processes use the worktree. It
// returns false, and the caller keeps the refusal it has, if nothing was closed.
func (operation tuiRemovalOperation) closeBlockingSession(ctx context.Context) (closed bool, err error) {
	if !closesWithDeletion(operation.row) {
		return false, nil
	}
	endpoints, err := operation.liveEndpoints(ctx, operation.endpointRequest)
	if err != nil || len(endpoints) == 0 {
		return false, nil
	}
	var pids []int32
	for _, endpoint := range endpoints {
		panes, err := operation.sessionPanes(ctx, endpoint)
		if err != nil || panes.HoldsCaller {
			return false, nil
		}
		pids = append(pids, panes.PIDs...)
	}
	path := operation.request.Path
	if lifecycle.CheckProcessesOutsideSession(ctx, path, pids) != nil {
		return false, nil
	}
	for _, endpoint := range endpoints {
		row := operation.row
		row.Endpoint, row.SessionName = endpoint, endpoint.SessionName
		killErr := operation.killSession(row)
		// The session can be gone even though closing it reported a problem.
		if _, readErr := operation.sessionPanes(ctx, endpoint); killErr == nil || readErr != nil {
			closed = true
		}
		err = errors.Join(err, killErr)
	}
	if !closed {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, sessionExitWait)
	defer cancel()
	for lifecycle.CheckProcessesOutsideSession(ctx, path, nil) != nil {
		select {
		case <-ctx.Done():
			return true, err
		case <-time.After(100 * time.Millisecond):
		}
	}
	return true, err
}
