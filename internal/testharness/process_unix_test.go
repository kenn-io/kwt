//go:build !windows

package testharness

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// go test's test binaries outlive a killed go test. Canceling must end every
// process the command started before the harness removes the tmux wrapper,
// or a surviving test would start servers in the account's socket directory.
func TestExecuteCommandEndsDescendantsWhenCanceled(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := executeCommand(ctx, os.Environ(), io.Discard, io.Discard,
			"/bin/sh", "-c", `sleep 60 & echo $! > "$1"; wait`, "sh", pidFile)
		done <- err
	}()

	var descendant int
	deadline := time.Now().Add(10 * time.Second)
	for descendant == 0 {
		if time.Now().After(deadline) {
			t.Fatal("descendant process did not start")
		}
		if data, err := os.ReadFile(pidFile); err == nil && strings.HasSuffix(string(data), "\n") {
			descendant, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("executeCommand did not return after cancellation")
	}

	if processExists(descendant) {
		if process, err := os.FindProcess(descendant); err == nil {
			_ = process.Kill()
		}
		t.Fatalf("descendant %d still runs after executeCommand returned", descendant)
	}
}

func TestEndProcessGroupWaitsPastDarwinZombieEPERM(t *testing.T) {
	t.Run("darwin waits through EPERM until ESRCH", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			responses := []error{nil, syscall.EPERM, syscall.EPERM, syscall.ESRCH}
			var signals []syscall.Signal
			endProcessGroupWith(4242, "darwin", func(pid int, sig syscall.Signal) error {
				if pid != -4242 {
					t.Fatalf("kill pid = %d, want -4242", pid)
				}
				signals = append(signals, sig)
				idx := len(signals) - 1
				if idx >= len(responses) {
					return syscall.ESRCH
				}
				return responses[idx]
			})
			if len(signals) != len(responses) {
				t.Fatalf("kill called %d times (%v), want %d", len(signals), signals, len(responses))
			}
			for i, sig := range signals {
				if sig != syscall.SIGKILL {
					t.Fatalf("call %d sent signal %v, want SIGKILL", i, sig)
				}
			}
		})
	})

	t.Run("linux stops immediately on EPERM", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			endProcessGroupWith(4242, "linux", func(pid int, sig syscall.Signal) error {
				if pid != -4242 {
					t.Fatalf("kill pid = %d, want -4242", pid)
				}
				calls++
				return syscall.EPERM
			})
			if calls != 1 {
				t.Fatalf("kill called %d times, want 1", calls)
			}
		})
	})

	t.Run("darwin stops at deadline when EPERM persists", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			calls := 0
			endProcessGroupWith(4242, "darwin", func(pid int, sig syscall.Signal) error {
				if pid != -4242 {
					t.Fatalf("kill pid = %d, want -4242", pid)
				}
				calls++
				return syscall.EPERM
			})
			if calls < 10 {
				t.Fatalf("kill called %d times, want repeated polls until deadline", calls)
			}
		})
	})
}

func TestCancelProcessGroupTreatsDarwinZombieEPERMAsDone(t *testing.T) {
	tests := []struct {
		name    string
		goos    string
		killErr error
		wantErr error
	}{
		{name: "darwin ESRCH", goos: "darwin", killErr: syscall.ESRCH, wantErr: os.ErrProcessDone},
		{name: "darwin EPERM", goos: "darwin", killErr: syscall.EPERM, wantErr: os.ErrProcessDone},
		{name: "darwin EINVAL", goos: "darwin", killErr: syscall.EINVAL, wantErr: syscall.EINVAL},
		{name: "linux ESRCH", goos: "linux", killErr: syscall.ESRCH, wantErr: os.ErrProcessDone},
		{name: "linux EPERM", goos: "linux", killErr: syscall.EPERM, wantErr: syscall.EPERM},
		{name: "live process group", goos: "darwin", killErr: nil, wantErr: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPID int
			var gotSig syscall.Signal
			err := cancelProcessGroup(4242, tt.goos, func(pid int, sig syscall.Signal) error {
				gotPID = pid
				gotSig = sig
				return tt.killErr
			})
			if gotPID != -4242 || gotSig != syscall.SIGKILL {
				t.Fatalf("kill(%d, %v), want (-4242, SIGKILL)", gotPID, gotSig)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("cancelProcessGroup error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
