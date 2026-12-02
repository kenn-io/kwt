//go:build !windows

package testharness

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// startProcessGroup runs the command in its own process group, so canceling
// it also ends the test binaries go test started. Killing go test alone
// leaves them running.
func startProcessGroup(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// endProcessGroup kills whatever remains of the command's process group and
// waits until it is empty. Detached tmux servers leave the group with setsid,
// so the harness stops those separately.
func endProcessGroup(command *exec.Cmd) {
	if command.Process == nil {
		return
	}
	group := -command.Process.Pid
	_ = syscall.Kill(group, syscall.SIGKILL)
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(group, 0) == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
}
