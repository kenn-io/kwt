package lifecycle

import (
	"context"
	"errors"
	"os/user"
	"runtime"
	"strconv"
	"testing"

	"github.com/shirou/gopsutil/v4/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/service"
)

type fakeWorktreeProcess struct {
	processID        int32
	workingDirectory string
	workingDirErr    error
	statuses         []string
	username         string
	uids             []uint32
}

func (p fakeWorktreeProcess) pid() int32 { return p.processID }

func (p fakeWorktreeProcess) CwdWithContext(context.Context) (string, error) {
	return p.workingDirectory, p.workingDirErr
}

func (p fakeWorktreeProcess) StatusWithContext(context.Context) ([]string, error) {
	return p.statuses, nil
}

func (p fakeWorktreeProcess) UidsWithContext(context.Context) ([]uint32, error) {
	if p.uids == nil {
		return nil, errors.New("not implemented")
	}
	return p.uids, nil
}

func (p fakeWorktreeProcess) UsernameWithContext(context.Context) (string, error) {
	return p.username, nil
}

func TestProcessGuardRejectsUninspectableCurrentUserProcess(t *testing.T) {
	currentUser, err := user.Current()
	require.NoError(t, err)

	err = rejectProcessCandidatesUsingWorktree(
		t.Context(),
		"/worktrees/topic",
		[]worktreeProcess{fakeWorktreeProcess{
			processID:     42,
			workingDirErr: errors.New("permission denied"),
			statuses:      []string{"running"},
			username:      currentUser.Username,
		}},
	)

	var inspectionErr *worktreeProcessInspectionError
	require.ErrorAs(t, err, &inspectionErr)
	require.Contains(t, err.Error(), "PID 42")
}

func TestProcessGuardJudgesUninspectableProcessByEffectiveUser(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows processes have no effective user ID")
	}
	currentUser, err := user.Current()
	require.NoError(t, err)
	parsed, err := strconv.ParseUint(currentUser.Uid, 10, 32)
	require.NoError(t, err)
	current := uint32(parsed)
	other := current + 1
	guard := func(uids []uint32) error {
		return rejectProcessCandidatesUsingWorktree(
			t.Context(),
			"/worktrees/topic",
			[]worktreeProcess{fakeWorktreeProcess{
				processID:     42,
				workingDirErr: errors.New("permission denied"),
				statuses:      []string{process.Running},
				username:      currentUser.Username,
				uids:          uids,
			}},
		)
	}

	require.NoError(t, guard([]uint32{current, other, other}),
		"a setuid program runs as another account")

	var inspectionErr *worktreeProcessInspectionError
	require.ErrorAs(t, guard([]uint32{other, current, current}), &inspectionErr)
}

func TestProcessGuardRejectsEmptyWorkingDirectoryForCurrentUserProcess(t *testing.T) {
	currentUser, err := user.Current()
	require.NoError(t, err)

	err = rejectProcessCandidatesUsingWorktree(
		t.Context(),
		"/worktrees/topic",
		[]worktreeProcess{fakeWorktreeProcess{
			processID: 42,
			statuses:  []string{"running"},
			username:  currentUser.Username,
		}},
	)

	var inspectionErr *worktreeProcessInspectionError
	require.ErrorAs(t, err, &inspectionErr)
	require.Contains(t, err.Error(), "PID 42")
}

func TestProcessGuardIgnoresZombieWithNoWorkingDirectory(t *testing.T) {
	currentUser, err := user.Current()
	require.NoError(t, err)

	err = rejectProcessCandidatesUsingWorktree(
		t.Context(),
		"/worktrees/topic",
		[]worktreeProcess{fakeWorktreeProcess{
			processID:     42,
			workingDirErr: errors.New("working directory unavailable"),
			statuses:      []string{process.Zombie},
			username:      currentUser.Username,
		}},
	)

	require.NoError(t, err)
}

func TestClassifyRemovalErrorReportsIndeterminateProcessInspection(t *testing.T) {
	err := classifyRemovalError(
		&worktreeProcessInspectionError{pids: []int32{42}},
		RemovalResult{Path: "/worktrees/topic"},
	)

	assert.True(t, service.IsCode(err, service.Conflict))
	typed := service.AsError(err)
	assert.Equal(t, "process_working_directory_indeterminate", typed.Details["reason"])
}
