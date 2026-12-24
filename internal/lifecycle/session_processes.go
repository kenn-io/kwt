package lifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kwt/service"
)

// onlyProcessesDetail marks a refusal of a RemovalRequest with ProcessCheckLast.
// A daemon that does not know the field never sets it.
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
