//go:build !darwin && !linux

package main

import "os"

type fileIdentity struct{}

const allocationAvailable = false

func fileAllocation(os.FileInfo) (fileIdentity, int64, bool) { return fileIdentity{}, 0, false }
