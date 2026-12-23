package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/process"
	kwt "go.kenn.io/kwt"
	"go.kenn.io/kwt/internal/credentials"
	"go.kenn.io/kwt/internal/lifecycle"
	workspaceRuntime "go.kenn.io/kwt/internal/workspace"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
)

// removalBlockers sorts the processes that stopped a removal by what the user
// has to do about each. The daemon reports process IDs only: this process
// knows its own ancestry and which tmux servers the user works with.
type removalBlockers struct {
	caller   []int32  // this kwt process and the processes that started it
	sessions []string // kwt sessions whose panes run the process
	others   []int32
}

// blockingProcessIDs returns the processes that made the lifecycle service
// refuse a removal, or nil when err reports anything else.
func blockingProcessIDs(err error) []int32 {
	var refusal *service.Error
	if !errors.As(err, &refusal) ||
		refusal.Details["reason"] != lifecycle.ProcessWorkingDirectoryLive {
		return nil
	}
	listed, _ := refusal.Details["process_ids"].(string)
	var pids []int32
	for field := range strings.SplitSeq(listed, ",") {
		if pid, parseErr := strconv.ParseInt(field, 10, 32); parseErr == nil {
			pids = append(pids, int32(pid))
		}
	}
	return pids
}

func classifyRemovalBlockers(
	ctx context.Context,
	pids []int32,
	panes map[string][]int32,
) removalBlockers {
	caller := processAncestry(ctx, int32(os.Getpid()))
	var blockers removalBlockers
	for _, pid := range pids {
		if slices.Contains(caller, pid) {
			blockers.caller = append(blockers.caller, pid)
			continue
		}
		ancestry := processAncestry(ctx, pid)
		owned := false
		for session, panePIDs := range panes {
			if !slices.ContainsFunc(panePIDs, func(pane int32) bool {
				return slices.Contains(ancestry, pane)
			}) {
				continue
			}
			owned = true
			if !slices.Contains(blockers.sessions, session) {
				blockers.sessions = append(blockers.sessions, session)
			}
		}
		if !owned {
			blockers.others = append(blockers.others, pid)
		}
	}
	slices.Sort(blockers.sessions)
	return blockers
}

// processAncestry returns pid and the processes above it, nearest first.
func processAncestry(ctx context.Context, pid int32) []int32 {
	var ancestry []int32
	// A reused process ID can make the parent links loop.
	for pid > 0 && !slices.Contains(ancestry, pid) {
		ancestry = append(ancestry, pid)
		parent, err := (&process.Process{Pid: pid}).PpidWithContext(ctx)
		if err != nil {
			break
		}
		pid = parent
	}
	return ancestry
}

// explain replaces a refusal that only lists process IDs with one that says
// what to close. A refusal caused only by unrelated processes stays as it is.
func (b removalBlockers) explain(err error, repositoryPath string) error {
	var refusal *service.Error
	if !errors.As(err, &refusal) || len(b.caller) == 0 && len(b.sessions) == 0 {
		return err
	}
	var reasons []string
	if len(b.caller) > 0 {
		reasons = append(reasons, fmt.Sprintf(
			"kwt was started from inside it (%s); run kwt from another directory, such as %s",
			processIDList(b.caller), repositoryPath,
		))
	}
	for _, session := range b.sessions {
		reasons = append(reasons, fmt.Sprintf(
			"its kwt session is still open; close it with: kwt tmux kill %s", session,
		))
	}
	if len(b.others) > 0 {
		reasons = append(reasons, fmt.Sprintf(
			"other processes work inside it (%s); stop them", processIDList(b.others),
		))
	}
	return service.NewError(
		refusal.Code,
		"worktree is in use: "+strings.Join(reasons, "; "),
		refusal.Retryable, refusal.Details, err,
	)
}

func processIDList(pids []int32) string {
	values := make([]string, len(pids))
	for index, pid := range pids {
		values[index] = strconv.Itoa(int(pid))
	}
	if len(values) == 1 {
		return "PID " + values[0]
	}
	return "PIDs " + strings.Join(values, ", ")
}

// worktreeSessionPanes maps each live session of a worktree to the processes
// tmux started in its panes.
func worktreeSessionPanes(
	ctx context.Context,
	cfg *models.Config,
	request kwt.RemovalRequest,
) map[string][]int32 {
	sessions := newConfiguredWorkspaceSessions(
		cfg, credentials.ProtectedNames(cfg), os.Stderr,
	)
	endpoints, err := sessions.LiveEndpoints(ctx, workspaceRuntime.Request{
		WorkspacePath:       request.Path,
		WorkspaceGeneration: request.ExpectedGeneration,
	})
	if err != nil {
		// The refusal still lists every process ID.
		return nil
	}
	return endpointPanes(ctx, endpoints, sessions.PanePIDs)
}

func endpointPanes(
	ctx context.Context,
	endpoints []workspaceRuntime.Endpoint,
	panePIDs func(context.Context, workspaceRuntime.Endpoint) ([]int32, error),
) map[string][]int32 {
	panes := make(map[string][]int32, len(endpoints))
	for _, endpoint := range endpoints {
		// Processes of a session that cannot be read are reported by ID.
		if pids, err := panePIDs(ctx, endpoint); err == nil {
			panes[endpoint.SessionName] = append(panes[endpoint.SessionName], pids...)
		}
	}
	return panes
}

// removeWorktreeForCommand removes a worktree through the daemon and explains
// a refusal caused by the worktree's own session or by the calling command.
func removeWorktreeForCommand(
	ctx context.Context,
	cfg *models.Config,
	request kwt.RemovalRequest,
) (kwt.RemovalResult, error) {
	result, err := removeDaemonWorktree(ctx, request)
	if pids := blockingProcessIDs(err); len(pids) > 0 {
		blockers := classifyRemovalBlockers(ctx, pids, worktreeSessionPanes(ctx, cfg, request))
		err = blockers.explain(err, request.RepositoryPath)
	}
	return result, err
}
