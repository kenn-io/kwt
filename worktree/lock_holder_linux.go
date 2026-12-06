//go:build linux

package worktree

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/unix"
)

func observePlatformLockHolder(ctx context.Context, lockPath string) *LockHolder {
	info, err := os.Stat(lockPath)
	if err != nil {
		return nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	major := unix.Major(uint64(stat.Dev))
	minor := unix.Minor(uint64(stat.Dev))
	target := fmt.Sprintf("%02x:%02x:%d", major, minor, stat.Ino)

	file, err := os.Open("/proc/locks")
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// Format: "<id>: FLOCK ADVISORY WRITE <pid> <major>:<minor>:<ino> <start> <end>"
		if len(fields) < 7 || fields[1] != "FLOCK" || fields[5] != target {
			continue
		}
		pid, err := strconv.Atoi(fields[4])
		if err != nil || pid <= 0 {
			continue
		}
		var command string
		if proc, err := process.NewProcessWithContext(ctx, int32(pid)); err == nil {
			command = readProcessCommand(ctx, proc)
		}
		return &LockHolder{PID: pid, Command: command}
	}
	return nil
}
