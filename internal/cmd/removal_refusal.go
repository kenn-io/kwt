package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/internal/utils"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

// explainRemovalRefusal says when the calling command or the worktree's own
// session keeps a worktree in use. The daemon reports process IDs only: it
// knows neither the caller's directory nor its tmux servers. The kill command
// names the exact session, because `kwt tmux kill` does not list sessions with
// an older or changed name.
func explainRemovalRefusal(
	ctx context.Context,
	err error,
	request workspaceRuntime.Request,
	liveEndpoints func(context.Context, workspaceRuntime.Request) ([]workspaceRuntime.Endpoint, error),
) error {
	var refusal *service.Error
	if !errors.As(err, &refusal) || refusal.Details["reason"] != lifecycle.ProcessWorkingDirectoryLive {
		return err
	}
	var causes []string
	if directory, cwdErr := os.Getwd(); cwdErr == nil && utils.IsSameOrChildPath(directory, request.WorkspacePath) {
		causes = append(causes, "you started kwt inside this worktree; run it from another directory")
	}
	// Without the sessions, the refusal still lists every process ID.
	endpoints, _ := liveEndpoints(ctx, request)
	for _, endpoint := range endpoints {
		causes = append(causes, "its kwt session is open; close it with: "+workspaceRuntime.KillCommandHint(endpoint))
	}
	if len(causes) == 0 {
		return err
	}
	return service.NewError(
		refusal.Code, fmt.Sprintf("%s (%s)", strings.Join(causes, "; "), refusal.Message),
		refusal.Retryable, refusal.Details, err,
	)
}

func removalRefusalReason(err error) string {
	var refusal *service.Error
	if !errors.As(err, &refusal) {
		return ""
	}
	reason, _ := refusal.Details["reason"].(string)
	return reason
}

func explainCommandRefusal(ctx context.Context, cfg *models.Config, err error, path, generation string) error {
	sessions := newConfiguredWorkspaceSessions(cfg, credentials.ProtectedNames(cfg), os.Stderr)
	request := workspaceRuntime.Request{WorkspacePath: path, WorkspaceGeneration: generation}
	return explainRemovalRefusal(ctx, err, request, sessions.LiveEndpoints)
}

func unreadableRemovalError(path, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" {
		reason = "worktree path is unreadable"
	}
	return fmt.Errorf("cannot remove unreadable worktree %s: %s", path, reason)
}
