//go:build darwin || linux

package main

import (
	"os"
	"syscall"
)

type fileIdentity struct{ device, inode uint64 }

const allocationAvailable = true

func fileAllocation(info os.FileInfo) (fileIdentity, int64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileIdentity{}, 0, false
	}
	return fileIdentity{uint64(stat.Dev), stat.Ino}, stat.Blocks * 512, true
}
