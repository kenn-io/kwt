//go:build darwin || linux

package main

import (
	"os"
	"syscall"
)

const allocationAvailable = true

func fileAllocation(info os.FileInfo) (int64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Blocks * 512, true
}
