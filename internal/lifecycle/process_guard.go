package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os/user"
	"slices"
	"strings"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/service"
)

type worktreeProcessConditionError struct{ pids []int32 }

type worktreeProcessInspectionError struct{ pids []int32 }

type worktreeProcess interface {
	pid() int32
	CwdWithContext(context.Context) (string, error)
	StatusWithContext(context.Context) ([]string, error)
	UsernameWithContext(context.Context) (string, error)
}

type systemWorktreeProcess struct{ *process.Process }

func (p systemWorktreeProcess) pid() int32 { return p.Pid }

func (e *worktreeProcessConditionError) Error() string {
	return e.summary() + processRemovalAdvice(e.pids)
}

func (e *worktreeProcessConditionError) summary() string {
	values := processIDStrings(e.pids)
	if len(values) == 1 {
		return fmt.Sprintf("worktree is in use by a process with its working directory inside it (PID %s)", values[0])
	}
	return fmt.Sprintf("worktree is in use by processes with working directories inside it (PIDs %s)", strings.Join(values, ", "))
}

func (e *worktreeProcessInspectionError) Error() string {
	return e.summary() + processRemovalAdvice(e.pids)
}

func (e *worktreeProcessInspectionError) summary() string {
	values := processIDStrings(e.pids)
	if len(values) == 1 {
		return fmt.Sprintf("cannot verify whether process PID %s uses the worktree because its working directory could not be inspected", values[0])
	}
	return fmt.Sprintf("cannot verify whether processes with PIDs %s use the worktree because their working directories could not be inspected", strings.Join(values, ", "))
}

func processRemovalAdvice(pids []int32) string {
	if len(pids) == 1 {
		return "; stop the process or rerun with --force"
	}
	return "; stop the processes or rerun with --force"
}

func processIDStrings(pids []int32) []string {
	values := make([]string, len(pids))
	for index, pid := range pids {
		values[index] = fmt.Sprintf("%d", pid)
	}
	return values
}

func rejectProcessesUsingWorktree(ctx context.Context, path string) error {
	processes, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return fmt.Errorf("inspect process working directories: %w", err)
	}
	candidates := make([]worktreeProcess, len(processes))
	for index, candidate := range processes {
		candidates[index] = systemWorktreeProcess{Process: candidate}
	}
	err = rejectProcessCandidatesUsingWorktree(ctx, path, candidates)
	var uninspectable *worktreeProcessInspectionError
	if !errors.As(err, &uninspectable) {
		return err
	}
	pids := slices.DeleteFunc(uninspectable.pids, func(pid int32) bool { return isLoginProcess(ctx, pid) })
	if len(pids) == 0 {
		return nil
	}
	return &worktreeProcessInspectionError{pids: pids}
}

// isLoginProcess recognizes the processes that keep a Linux login open. They
// run as the user for the whole login and always hide their working directory,
// so counting them would refuse every removal. None of them works in a checkout.
func isLoginProcess(ctx context.Context, pid int32) bool {
	name, err := (&process.Process{Pid: pid}).NameWithContext(ctx)
	return err == nil && slices.Contains([]string{"systemd", "(sd-pam)", "sshd", "sshd-session"}, name)
}

func rejectProcessCandidatesUsingWorktree(
	ctx context.Context,
	path string,
	processes []worktreeProcess,
) error {
	currentUser, err := user.Current()
	if err != nil {
		return fmt.Errorf("resolve current user for process inspection: %w", err)
	}
	pids := make([]int32, 0)
	uninspectablePIDs := make([]int32, 0)
	for _, candidate := range processes {
		if err := ctx.Err(); err != nil {
			return err
		}
		workingDirectory, err := candidate.CwdWithContext(ctx)
		if err != nil || workingDirectory == "" {
			statuses, statusErr := candidate.StatusWithContext(ctx)
			if statusErr == nil && slices.Contains(statuses, process.Zombie) {
				continue
			}
			username, usernameErr := candidate.UsernameWithContext(ctx)
			if usernameErr == nil && username == currentUser.Username {
				uninspectablePIDs = append(uninspectablePIDs, candidate.pid())
			}
			continue
		}
		if utils.IsSameOrChildPath(workingDirectory, path) {
			pids = append(pids, candidate.pid())
		}
	}
	if len(pids) > 0 {
		slices.Sort(pids)
		return &worktreeProcessConditionError{pids: pids}
	}
	if len(uninspectablePIDs) > 0 {
		slices.Sort(uninspectablePIDs)
		return &worktreeProcessInspectionError{pids: uninspectablePIDs}
	}
	return nil
}

// CheckWorktreeProcesses runs removal's live-process check for callers that
// have no force option to skip it. A refusal carries removal's conflict reason
// without the advice to use --force.
func CheckWorktreeProcesses(ctx context.Context, path string) error {
	err := rejectProcessesUsingWorktree(ctx, path)
	var inUse interface{ summary() string }
	if !errors.As(err, &inUse) {
		return err
	}
	refusal := service.AsError(classifyRemovalError(err, RemovalResult{Path: path}))
	return service.NewError(refusal.Code, inUse.summary(), refusal.Retryable, refusal.Details, err)
}
