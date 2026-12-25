package cmd

import (
	"context"
	"errors"
	"slices"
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

// closablePanes reads the session at endpoint. It returns false if the session
// must stay open: kwt cannot read it, kwt runs in it, or it has no running panes
// of its own to compare with the processes in the worktree.
func (read sessionPanesFunc) closablePanes(ctx context.Context, endpoint workspaceRuntime.Endpoint) (tmux.SessionPanes, bool) {
	panes, err := read(ctx, endpoint)
	if err != nil {
		return tmux.SessionPanes{}, false
	}
	// A process can lose TMUX from its environment.
	panes.HoldsCaller = panes.HoldsCaller || lifecycle.RunsInSession(ctx, panes.PIDs)
	return panes, !panes.HoldsCaller && len(panes.PIDs) > 0
}

func (b *tuiBackend) DescribeDeletion(ctx context.Context, row dashboard.Row) dashboard.SessionDeletion {
	if !closesWithDeletion(row) {
		return dashboard.SessionDeletion{}
	}
	panes, closable := b.sessionPanes.Load().closablePanes(ctx, row.Endpoint)
	return dashboard.SessionDeletion{
		Closes: closable, HoldsDashboard: panes.HoldsCaller, WorkingAgents: panes.WorkingAgents,
	}
}

// holdsDashboard reports whether this dashboard runs in the session at endpoint.
// The kwt remove command sets no sessionPanes, because --force also ends the
// session that the command runs in.
func (operation tuiRemovalOperation) holdsDashboard(ctx context.Context, endpoint tuiRemovalEndpoint) bool {
	if operation.sessionPanes == nil || endpoint.Protected || endpoint.Endpoint.IsCore() {
		return false
	}
	panes, _ := operation.sessionPanes.closablePanes(ctx, endpoint.Endpoint)
	return panes.HoldsCaller
}

// closeBlockingSession closes the worktree's own session if the deletion's
// question said so, only that session's processes use the worktree, and no agent
// works in it that the question did not name. It returns false, and the caller
// keeps the refusal it has, if nothing was closed.
func (operation tuiRemovalOperation) closeBlockingSession(ctx context.Context) (closed bool, err error) {
	if !operation.confirmed.Closes || !closesWithDeletion(operation.row) {
		return false, nil
	}
	endpoints, err := operation.liveEndpoints(ctx, operation.endpointRequest)
	if err != nil || len(endpoints) == 0 {
		return false, nil
	}
	var pids []int32
	for _, endpoint := range endpoints {
		panes, closable := operation.sessionPanes.closablePanes(ctx, endpoint)
		if !closable {
			return false, nil
		}
		for _, agent := range panes.WorkingAgents {
			if !slices.Contains(operation.confirmed.WorkingAgents, agent) {
				return false, nil
			}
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
		if killErr != nil {
			// The session can be gone even though closing it reported a problem.
			_, readErr := operation.sessionPanes(ctx, endpoint)
			closed = closed || errors.Is(readErr, tmux.ErrSessionAbsent)
		} else {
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
