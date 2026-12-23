package lifecycle

import (
	"context"
	"errors"
	"os/user"
	"runtime"
	"testing"

	"github.com/shirou/gopsutil/v4/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/service"
)

type fakeWorktreeProcess struct {
	processID        int32
	parentID         int32
	name             string
	workingDirectory string
	workingDirErr    error
	statuses         []string
	username         string
}

func (p fakeWorktreeProcess) pid() int32 { return p.processID }

func (p fakeWorktreeProcess) NameWithContext(context.Context) (string, error) { return p.name, nil }

func (p fakeWorktreeProcess) PpidWithContext(context.Context) (int32, error) { return p.parentID, nil }

func (p fakeWorktreeProcess) CwdWithContext(context.Context) (string, error) {
	return p.workingDirectory, p.workingDirErr
}

func (p fakeWorktreeProcess) StatusWithContext(context.Context) ([]string, error) {
	return p.statuses, nil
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

func TestProcessGuardIgnoresOnlyLinuxLoginProcesses(t *testing.T) {
	currentUser, err := user.Current()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, process, parentUser string
		ignored                   bool
	}{
		{name: "login process", process: "sshd-session", parentUser: "root", ignored: true},
		{name: "SSH server the user started", process: "sshd-session", parentUser: currentUser.Username},
		{name: "unknown process", process: "agent", parentUser: "root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := rejectProcessCandidatesUsingWorktree(t.Context(), "/worktrees/topic", []worktreeProcess{
				fakeWorktreeProcess{processID: 41, name: "parent", workingDirectory: "/", username: tc.parentUser},
				fakeWorktreeProcess{processID: 42, parentID: 41, name: tc.process, username: currentUser.Username},
			})

			if tc.ignored && runtime.GOOS == "linux" {
				require.NoError(t, err)
				return
			}
			var inspectionErr *worktreeProcessInspectionError
			require.ErrorAs(t, err, &inspectionErr)
		})
	}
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
