//go:build !windows

package testharness

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

// startProcessGroup runs the command in its own process group, so canceling
// it also ends the test binaries go test started. Killing go test alone
// leaves them running.
func startProcessGroup(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return cancelProcessGroup(command.Process.Pid, runtime.GOOS, syscall.Kill)
	}
}

func cancelProcessGroup(pid int, goos string, kill func(int, syscall.Signal) error) error {
	err := kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) || (goos == "darwin" && errors.Is(err, syscall.EPERM)) {
		return os.ErrProcessDone
	}
	return err
}

// endProcessGroup kills whatever remains of the command's process group and
// waits until it is empty. Detached tmux servers leave the group with setsid,
// so the harness stops those separately.
func endProcessGroup(command *exec.Cmd) {
	if command.Process == nil {
		return
	}
	endProcessGroupWith(command.Process.Pid, runtime.GOOS, syscall.Kill)
}

func endProcessGroupWith(pid int, goos string, kill func(int, syscall.Signal) error) {
	group := -pid
	deadline := time.Now().Add(10 * time.Second)
	for processGroupRemaining(goos, kill(group, syscall.SIGKILL)) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
}

func processGroupRemaining(goos string, err error) bool {
	if err == nil {
		return true
	}
	// On macOS, XNU's killpg1 skips exiting and zombie members and returns
	// EPERM until the last member is reaped and leaves the process group.
	return goos == "darwin" && errors.Is(err, syscall.EPERM)
}
