//go:build !darwin && !linux

package main

import "os"

const allocationAvailable = false

func fileAllocation(os.FileInfo) (int64, bool) { return 0, false }
