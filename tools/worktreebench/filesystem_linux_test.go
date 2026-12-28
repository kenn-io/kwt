package main

import (
	"testing"

	"golang.org/x/sys/unix"
)

// A tmpfs fixture measures memory, so results must not name the disk beneath it.
func TestFilesystemNamesTmpfs(t *testing.T) {
	const shm = "/dev/shm"
	var stat unix.Statfs_t
	if err := unix.Statfs(shm, &stat); err != nil || stat.Type != unix.TMPFS_MAGIC {
		t.Skip("/dev/shm is not a tmpfs")
	}
	// The test harness hides the process table, which also hides the mount table.
	t.Setenv("HOST_PROC", "/proc")
	if got := filesystemType(shm); got != "tmpfs" {
		t.Fatalf("filesystem = %q, want tmpfs", got)
	}
}
