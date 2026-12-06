package worktree

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLockHolderHelperProcess(t *testing.T) {
	lockPath := os.Getenv("KWT_TEST_HOLD_LOCK_PATH")
	if lockPath == "" {
		return
	}
	mode := os.Getenv("KWT_TEST_HOLD_LOCK_MODE")
	switch mode {
	case "coordinator":
		coord, err := NewCoordinator(LockPolicy{FileName: filepath.Base(lockPath)})
		if err != nil {
			fmt.Fprintf(os.Stderr, "helper coordinator error: %v\n", err)
			os.Exit(1)
		}
		err = coord.withFileLock(t.Context(), lockPath, func() error {
			fmt.Println("LOCKED")
			_, _ = io.ReadAll(os.Stdin)
			return nil
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "helper lock error: %v\n", err)
			os.Exit(1)
		}
	case "raw-flock":
		lock := flock.New(lockPath, flock.SetPermissions(0o600))
		if err := lock.Lock(); err != nil {
			fmt.Fprintf(os.Stderr, "helper raw flock error: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("LOCKED")
		_, _ = io.ReadAll(os.Stdin)
		_ = lock.Unlock()
	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		os.Exit(1)
	}
	os.Exit(0)
}

func useRealHostProc(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "linux" {
		t.Setenv("HOST_PROC", "/proc")
	}
}

func startLockHolderHelper(t *testing.T, lockPath, mode string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	useRealHostProc(t)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLockHolderHelperProcess$")
	cmd.Env = append(
		os.Environ(),
		"KWT_TEST_HOLD_LOCK_PATH="+lockPath,
		"KWT_TEST_HOLD_LOCK_MODE="+mode,
	)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "LOCKED", strings.TrimSpace(line))
	return cmd, stdin
}

func TestWithLockWaitReportsInProcessHolderOnTimeoutAndCancel(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "kwt-worktree.lock")
	coord, err := NewCoordinator(LockPolicy{FileName: "kwt-worktree.lock"})
	require.NoError(t, err)

	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- coord.withFileLock(t.Context(), lockPath, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-done
	})
	<-locked

	t.Run("timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		err = coord.withFileLock(ctx, lockPath, func() error { return nil })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		var waitErr *LockWaitError
		require.ErrorAs(t, err, &waitErr)
		require.NotNil(t, waitErr.Holder)
		assert.Equal(t, os.Getpid(), waitErr.Holder.PID)
		assert.NotEmpty(t, waitErr.Holder.Command)
		assert.Contains(t, err.Error(), fmt.Sprintf("pid %d", os.Getpid()))
	})

	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()

		err = coord.withFileLock(ctx, lockPath, func() error { return nil })
		require.ErrorIs(t, err, context.Canceled)
		var waitErr *LockWaitError
		require.ErrorAs(t, err, &waitErr)
		require.NotNil(t, waitErr.Holder)
		assert.Equal(t, os.Getpid(), waitErr.Holder.PID)
		assert.NotEmpty(t, waitErr.Holder.Command)
		assert.Contains(t, err.Error(), fmt.Sprintf("pid %d", os.Getpid()))
	})
}

func TestWithLockWaitReportsCrossProcessHolderAndCleansUpSidecar(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "kwt-worktree.lock")
	cmd, stdin := startLockHolderHelper(t, lockPath, "coordinator")
	coord, err := NewCoordinator(LockPolicy{FileName: "kwt-worktree.lock"})
	require.NoError(t, err)

	sidecarData, err := os.ReadFile(lockHolderPath(lockPath))
	require.NoError(t, err)
	var recorded lockHolderRecord
	require.NoError(t, json.Unmarshal(sidecarData, &recorded))
	assert.Equal(t, cmd.Process.Pid, recorded.PID)
	assert.Greater(t, recorded.CreateTimeMS, int64(0))

	t.Run("timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()

		err = coord.withFileLock(ctx, lockPath, func() error { return nil })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		var waitErr *LockWaitError
		require.ErrorAs(t, err, &waitErr)
		require.NotNil(t, waitErr.Holder)
		assert.Equal(t, cmd.Process.Pid, waitErr.Holder.PID)
		assert.NotEmpty(t, waitErr.Holder.Command)
		assert.Contains(t, err.Error(), fmt.Sprintf("pid %d", cmd.Process.Pid))
	})

	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(80 * time.Millisecond)
			cancel()
		}()

		err = coord.withFileLock(ctx, lockPath, func() error { return nil })
		require.ErrorIs(t, err, context.Canceled)
		var waitErr *LockWaitError
		require.ErrorAs(t, err, &waitErr)
		require.NotNil(t, waitErr.Holder)
		assert.Equal(t, cmd.Process.Pid, waitErr.Holder.PID)
		assert.NotEmpty(t, waitErr.Holder.Command)
	})

	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait())

	_, err = os.Lstat(lockHolderPath(lockPath))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestWithLockWaitReportsRawFlockHolderOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/locks fallback test")
	}
	lockPath := filepath.Join(t.TempDir(), "kwt-worktree.lock")
	cmd, _ := startLockHolderHelper(t, lockPath, "raw-flock")
	coord, err := NewCoordinator(LockPolicy{FileName: "kwt-worktree.lock"})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	err = coord.withFileLock(ctx, lockPath, func() error { return nil })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var waitErr *LockWaitError
	require.ErrorAs(t, err, &waitErr)
	require.NotNil(t, waitErr.Holder)
	assert.Equal(t, cmd.Process.Pid, waitErr.Holder.PID)
	assert.NotEmpty(t, waitErr.Holder.Command)
}

func TestLockHolderSidecarRefusesSymlinkAndBoundsReads(t *testing.T) {
	useRealHostProc(t)
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "kwt-worktree.lock")
	holderPath := lockHolderPath(lockPath)

	t.Run("accepts valid sidecar matching current process", func(t *testing.T) {
		record := currentLockHolderRecord(t.Context())
		require.Greater(t, record.CreateTimeMS, int64(0))
		require.True(t, writeLockHolder(lockPath, record))
		t.Cleanup(func() { clearLockHolder(lockPath) })

		holder := readLockHolderFile(t.Context(), lockPath)
		require.NotNil(t, holder)
		assert.Equal(t, os.Getpid(), holder.PID)
		assert.NotEmpty(t, holder.Command)
	})

	t.Run("does not follow or unlink planted symlink", func(t *testing.T) {
		target := filepath.Join(dir, "sentinel.txt")
		const sentinel = "do-not-overwrite"
		require.NoError(t, os.WriteFile(target, []byte(sentinel), 0o600))
		if err := os.Symlink(target, holderPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(holderPath) })

		coord, err := NewCoordinator(LockPolicy{FileName: "kwt-worktree.lock"})
		require.NoError(t, err)
		require.NoError(t, coord.withFileLock(t.Context(), lockPath, func() error {
			return nil
		}))

		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, sentinel, string(data))
		info, err := os.Lstat(holderPath)
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&os.ModeSymlink)
	})

	t.Run("rejects oversized sidecar", func(t *testing.T) {
		record := currentLockHolderRecord(t.Context())
		require.Greater(t, record.CreateTimeMS, int64(0))
		encoded, err := json.Marshal(record)
		require.NoError(t, err)
		padding := strings.Repeat(" ", maxLockHolderBytes+1)
		oversized := append([]byte(padding), encoded...)
		require.NoError(t, os.WriteFile(holderPath, oversized, 0o600))
		t.Cleanup(func() { _ = os.Remove(holderPath) })

		assert.Nil(t, readLockHolderFile(t.Context(), lockPath))
	})

	t.Run("rejects sidecar missing create time", func(t *testing.T) {
		encoded, err := json.Marshal(lockHolderRecord{
			PID:     os.Getpid(),
			Command: "kwt list",
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(holderPath, encoded, 0o600))
		t.Cleanup(func() { _ = os.Remove(holderPath) })

		assert.Nil(t, readLockHolderFile(t.Context(), lockPath))
	})

	t.Run("rejects sidecar with mismatched create time", func(t *testing.T) {
		encoded, err := json.Marshal(lockHolderRecord{
			PID:          os.Getpid(),
			CreateTimeMS: 1,
			Command:      "kwt list",
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(holderPath, encoded, 0o600))
		t.Cleanup(func() { _ = os.Remove(holderPath) })

		assert.Nil(t, readLockHolderFile(t.Context(), lockPath))
	})
}

func TestLockCommandRedactionAndSanitization(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "kwt exec drops target and child arguments",
			args: []string{"/usr/local/bin/kwt", "exec", "feat-auth", "--", "curl", "-H", "Authorization: Bearer secret"},
			want: "kwt exec",
		},
		{
			name: "kwt daemon start keeps two-level subcommand and drops flags",
			args: []string{"/opt/bin/kwt", "daemon", "start", "--home", "/tmp/private"},
			want: "kwt daemon start",
		},
		{
			name: "kwt pr import keeps subcommand and drops PR number and flags",
			args: []string{"kwt", "pr", "import", "42", "--project", "github.com/org/private"},
			want: "kwt pr import",
		},
		{
			name: "kwt serve keeps single subcommand",
			args: []string{"/usr/local/bin/kwt", "serve"},
			want: "kwt serve",
		},
		{
			name: "kwt.exe preserves subcommand on windows-style executable",
			args: []string{"kwt.exe", "prune", "--merged"},
			want: "kwt.exe prune",
		},
		{
			name: "kwt stops at flags before subcommand",
			args: []string{"kwt", "--config", "/secret/path", "list"},
			want: "kwt",
		},
		{
			name: "git keeps known subcommand only",
			args: []string{"/usr/bin/git", "worktree", "add", "/secret/path", "secret-branch"},
			want: "git worktree",
		},
		{
			name: "unrelated binary keeps basename only",
			args: []string{"/usr/bin/python3", "-c", "token='super-secret'"},
			want: "python3",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sanitizeLockCommand(formatProcessArgs(tc.args)))
		})
	}

	t.Run("strips C0 DEL and C1 control sequences", func(t *testing.T) {
		raw := "kwt\x1b[31m\x7f\u009b31m\u0085serve\n\tnow"
		got := sanitizeLockCommand(raw)
		assert.Equal(t, "kwt [31m 31m serve now", got)
		for _, r := range got {
			assert.False(t, r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f), "unexpected control rune %U", r)
		}
	})
}
