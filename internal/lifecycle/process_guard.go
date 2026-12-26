package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os/user"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kwt/internal/utils"
	"go.kenn.io/kwt/service"
)

type worktreeProcessConditionError struct{ pids []int32 }

type worktreeProcessInspectionError struct{ pids []int32 }

type worktreeProcess interface {
	pid() int32
	NameWithContext(context.Context) (string, error)
	PpidWithContext(context.Context) (int32, error)
	CwdWithContext(context.Context) (string, error)
	StatusWithContext(context.Context) ([]string, error)
	UidsWithContext(context.Context) ([]uint32, error)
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

// runsAsUser judges a process by its effective user. A setuid program such as
// sudo keeps the caller as its real user, but runs as another account.
func runsAsUser(ctx context.Context, candidate worktreeProcess, account *user.User) bool {
	// The IDs are real, effective, and saved. Windows reports none.
	if uids, err := candidate.UidsWithContext(ctx); err == nil && len(uids) > 1 {
		return strconv.FormatUint(uint64(uids[1]), 10) == account.Uid
	}
	username, err := candidate.UsernameWithContext(ctx)
	return err == nil && username == account.Username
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
	return rejectProcessCandidatesUsingWorktree(ctx, path, candidates)
}

// isLoginProcess recognizes the Linux processes that serve a login and the key
// agents that usually stay for the rest of it. They run as the user and always
// hide their working directory, so counting them would refuse every removal. A
// coding agent can hide its directory the same way, so every process not listed
// here must still count.
func isLoginProcess(ctx context.Context, candidate worktreeProcess, processes []worktreeProcess) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	name, err := candidate.NameWithContext(ctx)
	if err != nil {
		return false
	}
	switch name {
	case "systemd", "(sd-pam)", "ssh-agent", "gpg-agent":
		return true
	case "sshd", "sshd-session":
		// The system's SSH server keeps a root parent for each login. One that a
		// user started, such as a test server, may run in a worktree.
		parentPID, err := candidate.PpidWithContext(ctx)
		if err != nil {
			return false
		}
		for _, parent := range processes {
			if parent.pid() == parentPID {
				username, err := parent.UsernameWithContext(ctx)
				return err == nil && username == "root"
			}
		}
	}
	return false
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
			if isLoginProcess(ctx, candidate, processes) {
				continue
			}
			statuses, statusErr := candidate.StatusWithContext(ctx)
			if statusErr == nil && slices.Contains(statuses, process.Zombie) {
				continue
			}
			if runsAsUser(ctx, candidate, currentUser) {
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
