package daemon

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/lifecycle"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

func TestAllowedProblemDetailsPreservesLockHolderFields(t *testing.T) {
	details := map[string]any{
		"lock_holder_pid":     4242,
		"lock_holder_command": "kwt serve",
		"unexpected":          "dropped",
	}
	for _, code := range []service.Code{
		service.InventoryTimeout,
		service.InventoryFailed,
		service.Busy,
		service.ProtectedEndpointInventoryIncomplete,
		service.OperationOutcomeUnknown,
	} {
		t.Run(string(code), func(t *testing.T) {
			filtered := allowedProblemDetails(code, details)
			require.NotNil(t, filtered)
			assert.Equal(t, 4242, filtered["lock_holder_pid"])
			assert.Equal(t, "kwt serve", filtered["lock_holder_command"])
			assert.NotContains(t, filtered, "unexpected")
		})
	}
}

func TestProblemNamesProcessesThatBlockRemoval(t *testing.T) {
	problem := problemFromError(service.NewError(
		service.Conflict, "worktree is in use", true,
		map[string]any{"reason": lifecycle.ProcessWorkingDirectoryLive, "process_ids": "42,77"}, nil,
	))

	assert.Equal(t, "42,77", problem.Details["process_ids"])
	assert.Equal(t, lifecycle.ProcessWorkingDirectoryLive, problem.Details["reason"])
}

func TestOperationFailureIncludesLockHolderDetails(t *testing.T) {
	descriptor := operationFailure(&shared.LockWaitError{
		Path:   "/repo/.git/kwt-worktree.lock",
		Holder: &shared.LockHolder{PID: 6060, Command: "kwt doctor"},
		Err:    context.Canceled,
	})
	assert.Equal(t, service.OperationOutcomeUnknown, descriptor.Code)
	assert.False(t, descriptor.Retryable)
	assert.Contains(t, descriptor.Message, "pid 6060")
	assert.Contains(t, descriptor.Message, "kwt doctor")
	require.NotNil(t, descriptor.Details)
	assert.Equal(t, 6060, descriptor.Details["lock_holder_pid"])
	assert.Equal(t, "kwt doctor", descriptor.Details["lock_holder_command"])
}
