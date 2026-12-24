package cmd

import (
	"context"
	"errors"
	"fmt"
	"os/signal"
	"syscall"

	"go.kenn.io/kwt/internal/cmd/cli"
	"go.kenn.io/kwt/internal/discovery"
	"go.kenn.io/kwt/internal/pullrequest"
	"go.kenn.io/kwt/internal/tmux"
	dashboard "go.kenn.io/kwt/internal/tui"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
)

type removedWorktree struct{ path, generation string }

// stopRemovedSessions stops the sessions of worktrees that a forced removal
// deleted and adds any failure to removalErr. Callers run it last: kwt may be
// running inside one of these sessions. Ignoring the hangup lets it still stop
// the rest.
func stopRemovedSessions(
	ctx context.Context,
	command *cli.CommandContext,
	removed []removedWorktree,
	removalErr error,
) error {
	if !removeForce {
		return removalErr
	}
	signal.Ignore(syscall.SIGHUP)
	defer signal.Reset(syscall.SIGHUP)
	var stopErrs []error
	for _, worktree := range removed {
		if err := stopRemovedSession(ctx, command, worktree); err != nil {
			stopErrs = append(stopErrs, fmt.Errorf("removed %s, but its session may still run: %w", worktree.path, err))
		}
	}
	if len(stopErrs) == 0 {
		return removalErr
	}
	failures := &removalFailures{}
	if removalErr != nil && !errors.As(removalErr, &failures) {
		// Nothing has printed removalErr yet, so report everything together.
		return errors.Join(append([]error{removalErr}, stopErrs...)...)
	}
	for _, err := range stopErrs {
		failures.add(command, err)
	}
	return failures
}

func stopRemovedSession(ctx context.Context, command *cli.CommandContext, worktree removedWorktree) error {
	protected, provenanceErr := protectedRemovalEndpoint(ctx, worktree)
	// The generation marker identifies the session, so its name is not needed.
	row := dashboard.Row{
		Entry: &discovery.GlobalWorktreeEntry{
			Path: worktree.path, Generation: worktree.generation,
			Protected: protected.SocketName != "",
		},
		Endpoint: protected,
	}
	backend := newTUIBackendWithLaunchDir(command.Config, "")
	return errors.Join(provenanceErr, tuiRemovalOperation{
		row: row, endpointRequest: removalEndpointRequest(row),
		liveEndpoints:         backend.liveEndpoints,
		cleanupEndpoint:       backend.cleanupEndpoint,
		killProtectedEndpoint: backend.killProtectedEndpoint,
	}.stopSessions(ctx))
}

// protectedRemovalEndpoint returns the private tmux endpoint of an imported
// pull request's worktree, or an empty endpoint for any other worktree.
func protectedRemovalEndpoint(ctx context.Context, worktree removedWorktree) (workspaceRuntime.Endpoint, error) {
	var endpoint workspaceRuntime.Endpoint
	err := pullrequest.NewFileStore(pullrequest.DefaultStorePath()).View(ctx, func(records map[string]pullrequest.Provenance) error {
		for _, record := range records {
			workspace := record.Workspace
			exact := workspace.Generation == worktree.generation
			// A record without a generation can be left from an earlier worktree at
			// this path, so it only counts when no record matches exactly.
			legacy := workspace.Generation == "" && utils.PathKey(workspace.Path) == utils.PathKey(worktree.path)
			if workspace.SessionName == "" || !exact && !legacy {
				continue
			}
			endpoint = workspaceRuntime.Endpoint{
				SessionName: workspace.SessionName,
				SocketName:  tmux.ProtectedWorkspaceSocketName(workspace.SessionName, workspace.Path),
			}
			if exact {
				return nil
			}
		}
		return nil
	})
	if err != nil {
		return endpoint, fmt.Errorf("read pull-request provenance: %w", err)
	}
	return endpoint, nil
}
