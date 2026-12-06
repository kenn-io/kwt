package lifecycle

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kwt/internal/git"
	"go.kenn.io/kwt/pkg/models"
	"go.kenn.io/kwt/service"
	shared "go.kenn.io/kwt/worktree"
)

func TestClassifyInventoryErrorIncludesLockHolderOnTimeoutAndCancel(t *testing.T) {
	t.Run("deadline exceeded", func(t *testing.T) {
		err := classifyInventoryError(&shared.LockWaitError{
			Path:   "/repo/.git/kwt-worktree.lock",
			Holder: &shared.LockHolder{PID: 4242, Command: "kwt serve"},
			Err:    context.DeadlineExceeded,
		})
		typed := service.AsError(err)
		require.NotNil(t, typed)
		assert.Equal(t, service.InventoryTimeout, typed.Code)
		assert.True(t, typed.Retryable)
		assert.Contains(t, typed.Message, "pid 4242")
		assert.Contains(t, typed.Message, "kwt serve")
		assert.Equal(t, 4242, typed.Details["lock_holder_pid"])
		assert.Equal(t, "kwt serve", typed.Details["lock_holder_command"])
	})

	t.Run("canceled", func(t *testing.T) {
		err := classifyInventoryError(&shared.LockWaitError{
			Path:   "/repo/.git/kwt-worktree.lock",
			Holder: &shared.LockHolder{PID: 5151, Command: "kwt doctor"},
			Err:    context.Canceled,
		})
		typed := service.AsError(err)
		require.NotNil(t, typed)
		assert.Equal(t, service.InventoryFailed, typed.Code)
		assert.True(t, typed.Retryable)
		assert.Contains(t, typed.Message, "pid 5151")
		assert.Contains(t, typed.Message, "kwt doctor")
		assert.Equal(t, 5151, typed.Details["lock_holder_pid"])
		assert.Equal(t, "kwt doctor", typed.Details["lock_holder_command"])
	})
}

func TestScanRepositoriesPreservesLockWaitErrorOnContextDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	expected := &shared.LockWaitError{
		Path:   "/repo/.git/kwt-worktree.lock",
		Holder: &shared.LockHolder{PID: 7777, Command: "kwt prune"},
		Err:    context.Canceled,
	}

	_, err := scanRepositories(ctx, []string{"/repo-a"}, func(context.Context, string) ([]Entry, error) {
		cancel()
		return nil, expected
	})

	require.ErrorIs(t, err, context.Canceled)
	var waitErr *shared.LockWaitError
	require.ErrorAs(t, err, &waitErr)
	require.NotNil(t, waitErr.Holder)
	assert.Equal(t, 7777, waitErr.Holder.PID)
	assert.Equal(t, "kwt prune", waitErr.Holder.Command)
}

func TestClassifyRemovalErrorIncludesLockHolderOnTimeoutAndCancel(t *testing.T) {
	result := RemovalResult{Path: "/work/wt", Branch: "feat"}

	t.Run("timeout", func(t *testing.T) {
		err := classifyRemovalError(&shared.LockWaitError{
			Path:   "/repo/.git/kwt-worktree.lock",
			Holder: &shared.LockHolder{PID: 8888, Command: "kwt doctor"},
			Err:    context.DeadlineExceeded,
		}, result)
		typed := service.AsError(err)
		require.NotNil(t, typed)
		assert.Equal(t, service.Busy, typed.Code)
		assert.True(t, typed.Retryable)
		assert.Contains(t, typed.Message, "timed out")
		assert.Contains(t, typed.Message, "pid 8888")
		assert.Contains(t, typed.Message, "kwt doctor")
		assert.Equal(t, 8888, typed.Details["lock_holder_pid"])
		assert.Equal(t, "kwt doctor", typed.Details["lock_holder_command"])
	})

	t.Run("cancel", func(t *testing.T) {
		err := classifyRemovalError(&shared.LockWaitError{
			Path:   "/repo/.git/kwt-worktree.lock",
			Holder: &shared.LockHolder{PID: 9999},
			Err:    context.Canceled,
		}, result)
		typed := service.AsError(err)
		require.NotNil(t, typed)
		assert.Equal(t, service.Busy, typed.Code)
		assert.True(t, typed.Retryable)
		assert.Contains(t, typed.Message, "canceled")
		assert.Contains(t, typed.Message, "pid 9999")
		assert.Equal(t, 9999, typed.Details["lock_holder_pid"])
		assert.NotContains(t, typed.Details, "lock_holder_command")
	})
}

func TestClassifyProjectRemovalFailureIncludesLockHolder(t *testing.T) {
	err := classifyProjectRemovalFailure(&shared.LockWaitError{
		Path:   "/repo/.git/kwt-worktree.lock",
		Holder: &shared.LockHolder{PID: 3131, Command: "kwt list"},
		Err:    context.DeadlineExceeded,
	})
	typed := service.AsError(err)
	require.NotNil(t, typed)
	assert.Equal(t, service.ProtectedEndpointInventoryIncomplete, typed.Code)
	assert.True(t, typed.Retryable)
	assert.Contains(t, typed.Message, "pid 3131")
	assert.Contains(t, typed.Message, "kwt list")
	assert.Equal(t, 3131, typed.Details["lock_holder_pid"])
	assert.Equal(t, "kwt list", typed.Details["lock_holder_command"])
}

func TestGlobalInventoryRefreshTimeoutPreservesLockHolder(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Setenv("HOST_PROC", "/proc")
	}
	baseDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repoDir := filepath.Join(baseDir, "repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Test"},
		{"config", "user.email", "test@example.com"},
		{"commit", "--allow-empty", "-m", "initial"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, runErr := cmd.CombinedOutput()
		require.NoError(t, runErr, "git %v: %s", args, string(out))
	}

	repo, err := git.NewWithContext(t.Context(), repoDir).WorktreeRepository(t.Context(), nil)
	require.NoError(t, err)

	locked := make(chan struct{})
	release := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- repo.WithLock(t.Context(), func(*shared.Scope) error {
			close(locked)
			<-release
			return nil
		})
	}()
	t.Cleanup(func() {
		close(release)
		<-lockDone
	})
	<-locked

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()

	_, loadErr := (&currentSource{}).loadGlobal(ctx, &models.Config{
		Worktree: models.WorktreeConfig{BaseDir: baseDir},
	})
	require.ErrorIs(t, loadErr, context.DeadlineExceeded)
	classified := service.AsError(classifyInventoryError(loadErr))
	require.NotNil(t, classified)
	assert.Equal(t, service.InventoryTimeout, classified.Code)
	assert.Equal(t, os.Getpid(), classified.Details["lock_holder_pid"])
	assert.NotEmpty(t, classified.Details["lock_holder_command"])
}
