package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kwt/service"
)

// onlyProcessesDetail marks a refusal of a RemovalRequest with ProcessCheckLast.
const onlyProcessesDetail = "only_processes"

// OnlyProcessesBlockRemoval reports whether err refused a removal that passed
// every check except the live-process check.
func OnlyProcessesBlockRemoval(err error) bool {
	var refusal *service.Error
	if !errors.As(err, &refusal) {
		return false
	}
	only, _ := refusal.Details[onlyProcessesDetail].(bool)
	return only
}

// RunsInSession reports whether this process is, or descends from, one of the
// given tmux pane processes.
func RunsInSession(ctx context.Context, panes []int32) bool {
	pid := int32(os.Getpid())
	// Windows keeps the ID of a parent that has exited. Once another process
	// reuses that ID, the parents can form a loop.
	seen := make(map[int32]bool)
	for pid > 1 && !seen[pid] {
		if slices.Contains(panes, pid) {
			return true
		}
		seen[pid] = true
		current, err := process.NewProcessWithContext(ctx, pid)
		if err != nil {
			return false
		}
		if pid, err = current.PpidWithContext(ctx); err != nil {
			return false
		}
	}
	return false
}

// CheckProcessesOutsideSession runs the live-process check without the processes
// that descend from the given tmux pane processes.
func CheckProcessesOutsideSession(ctx context.Context, path string, panes []int32) error {
	processes, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return fmt.Errorf("inspect process working directories: %w", err)
	}
	inSession := make(map[int32]bool, len(processes))
	for _, pane := range panes {
		inSession[pane] = true
	}
	parents := make(map[int32]int32, len(processes))
	for _, candidate := range processes {
		// A process can exit during the scan.
		if parent, err := candidate.PpidWithContext(ctx); err == nil {
			parents[candidate.Pid] = parent
		}
	}
	var outside []worktreeProcess
	for _, candidate := range processes {
		// The bound ends a loop made by a PID that was reused during the scan.
		pid := candidate.Pid
		for steps := 0; pid > 1 && !inSession[pid] && steps < len(parents); steps++ {
			pid = parents[pid]
		}
		if !inSession[pid] {
			outside = append(outside, systemWorktreeProcess{Process: candidate})
		}
	}
	return rejectProcessCandidatesUsingWorktree(ctx, path, outside)
}
